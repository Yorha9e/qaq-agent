package feedback

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func feedbackScenarioV2FixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios-v2.jsonl")
}

func loadFeedbackScenarioV2Fixture(t *testing.T) []Scenario {
	t.Helper()
	scenarios, err := LoadScenariosJSONL(feedbackScenarioV2FixturePath())
	if err != nil {
		t.Fatalf("LoadScenariosJSONL: %v", err)
	}
	return scenarios
}

// TestFeedbackScenarioV1FixtureStillPasses 是回归护栏：v1 场景（已发布结果的口径）
// 在共享 resolver / fail-closed / 精确 scope 判定之后必须逐条仍然通过。
func TestFeedbackScenarioV1FixtureStillPasses(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	report := RunScenarios(scenarios)
	if report.ScenarioCount != 16 || report.Failed != 0 {
		for _, scenario := range report.Scenarios {
			if !scenario.Pass {
				t.Errorf("%s failed: %s", scenario.ID, scenario.Reason)
			}
		}
		t.Fatalf("v1 fixture must still pass: %+v", report)
	}
}

// TestFeedbackScenarioV2FixtureCoverage 检查 v2 场景集的规模、边界声明与
// 逐条通过。
func TestFeedbackScenarioV2FixtureCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	if len(scenarios) != 36 {
		t.Fatalf("scenario count: expected 36 got %d", len(scenarios))
	}
	report := RunScenarios(scenarios)
	if report.ScenarioCount != 36 || report.Passed != 36 || report.Failed != 0 {
		for _, scenario := range report.Scenarios {
			if !scenario.Pass {
				t.Errorf("%s failed: %s", scenario.ID, scenario.Reason)
			}
		}
		t.Fatalf("v2 report summary: %+v", report)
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

// TestFeedbackScenarioV2CategoryCoverage 锁定 v2 覆盖的类别（每个 code-critic
// 缺口都必须有对应场景）。
func TestFeedbackScenarioV2CategoryCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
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
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("categories:\nexpected %v\ngot      %v", want, got)
	}
}

// TestFeedbackScenarioGateRuleCoverage 覆盖 F-02：回归门的每一条失败规则都必须
// 至少有一个场景真正触发（不能只存在于代码里）。
func TestFeedbackScenarioGateRuleCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	report := RunScenarios(scenarios)
	seen := map[string]bool{}
	for _, result := range report.Scenarios {
		for _, step := range result.Steps {
			for _, code := range step.ReasonCodes {
				seen[code] = true
			}
		}
	}
	want := []string{
		"metric_regressed:GT",
		"questions_mismatch:3!=4",
		"metric_denominator_mismatch:GT",
		"core_diff_count_nonzero:2",
		"metric_invalid:GT",
		"metric_zero_denominator_nonzero:GT",
	}
	for _, reason := range want {
		if !seen[reason] {
			t.Errorf("gate rule %q is not covered by any scenario", reason)
		}
	}
	// ShadowValidated / AppliedToRuntime=false 的断言必须存在。
	validated := false
	for _, result := range report.Scenarios {
		for scope, state := range result.States {
			if state.ShadowValidated {
				validated = true
			}
			if state.AppliedToRuntime {
				t.Errorf("%s scope %s applied_to_runtime must be false", result.ID, scope)
			}
		}
	}
	if !validated {
		t.Error("no scenario observes shadow_validated=true")
	}
}

// TestFeedbackScenarioCorruptionCoverage 覆盖 F-03：四种篡改都必须有场景。
func TestFeedbackScenarioCorruptionCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	kinds := map[string]bool{}
	for _, scenario := range scenarios {
		for _, step := range scenario.Steps {
			if step.Corrupt != nil {
				kinds[step.Corrupt.Kind] = true
			}
		}
	}
	for _, kind := range []string{
		ScenarioCorruptChainHash, ScenarioCorruptChainPrevHash,
		ScenarioCorruptRecordedStateHash, ScenarioCorruptProjectionEvent,
	} {
		if !kinds[kind] {
			t.Errorf("corruption kind %q is not covered by any scenario", kind)
		}
	}
}

// TestFeedbackScenarioFailClosedIsReachable 覆盖 F-03：篡改后的重放必须 fail-closed
// （而不是返回一条「看起来正常」的时间线）。
func TestFeedbackScenarioFailClosedIsReachable(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	report := RunScenarios(scenarios)
	failClosed := 0
	for _, result := range report.Scenarios {
		for _, replay := range result.Replays {
			if replay.Report.FailClosed {
				failClosed++
				// 链被篡改 → chain_verified=false；链完整但记录哈希对不上 →
				// 必须给出 mismatch 明细。
				if replay.Report.ChainVerified && len(replay.Report.Mismatches) == 0 {
					t.Errorf("%s replay %s: a fail-closed replay must disclose the mismatch",
						result.ID, replay.Name)
				}
			}
		}
	}
	if failClosed < 3 {
		t.Fatalf("expected at least three fail-closed replays, got %d", failClosed)
	}
}

// TestFeedbackScenarioRollbackUsesPreRollbackTargetHash 覆盖 F-03：回滚断言必须使用
// 回滚发生前保存的目标哈希。
func TestFeedbackScenarioRollbackUsesPreRollbackTargetHash(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	report := RunScenarios(scenarios)
	checked := 0
	for _, result := range report.Scenarios {
		if result.Rollback == nil {
			continue
		}
		checked++
		if !result.Rollback.TargetSaved {
			t.Errorf("%s: the rollback target hash must be captured before the rollback", result.ID)
		}
		if !result.Rollback.HashMatches {
			t.Errorf("%s: the rollback must restore the captured target hash: %+v", result.ID, result.Rollback)
		}
	}
	if checked == 0 {
		t.Fatal("no scenario exercises the rollback hash assertion")
	}
}

// TestFeedbackScenarioExtraScopeFails 覆盖 F-07：expect_final.states 必须与投影出的
// scope 集合精确相等，多余 scope 必须失败。
func TestFeedbackScenarioExtraScopeFails(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	var index = -1
	for i := range scenarios {
		if scenarios[i].ID == "scope-idempotency" {
			index = i
		}
	}
	if index < 0 {
		t.Fatal("scenario scope-idempotency not found")
	}
	// 抹掉其中一个 scope 的期望 → 投影里的额外 scope 必须让场景失败。
	delete(scenarios[index].ExpectFinal.States, "project:proj-beta")
	report := RunScenarios(scenarios)
	result := report.Scenarios[index]
	if result.Pass {
		t.Fatalf("an undeclared scope must fail the scenario: %+v", result)
	}
	if !strings.Contains(result.Reason, "final state scopes") {
		t.Fatalf("the failure must name the scope mismatch: %s", result.Reason)
	}
}

// TestFeedbackScenarioMissingScopeFails 覆盖 F-07：声明了但没有投影出来的 scope 同样
// 必须失败。
func TestFeedbackScenarioMissingScopeFails(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	var index = -1
	for i := range scenarios {
		if scenarios[i].ID == "scope-idempotency" {
			index = i
		}
	}
	if index < 0 {
		t.Fatal("scenario scope-idempotency not found")
	}
	scenarios[index].ExpectFinal.States["project:proj-gamma"] = ExpectedState{
		Refs: map[string]ExpectedRef{}, Entities: map[string]ExpectedEntity{}, Gaps: []ExpectedGap{},
	}
	report := RunScenarios(scenarios)
	result := report.Scenarios[index]
	if result.Pass {
		t.Fatalf("a declared but missing scope must fail the scenario: %+v", result)
	}
	if !strings.Contains(result.Reason, "final state scopes") {
		t.Fatalf("the failure must name the scope mismatch: %s", result.Reason)
	}
}

// TestFeedbackStateHashIncludesScope 覆盖 F-06：state_hash 必须包含 scope，
// 同样的内容在不同 scope 下必须得到不同的哈希。
func TestFeedbackStateHashIncludesScope(t *testing.T) {
	state := EmptyState("project:proj-alpha")
	alphaHash := StateHash(state)
	if alphaHash != state.StateHash {
		t.Fatalf("empty state hash mismatch: %s vs %s", alphaHash, state.StateHash)
	}
	state.Scope = "project:proj-beta"
	betaHash := StateHash(state)
	if alphaHash == betaHash {
		t.Fatalf("the state hash must include the scope: %s", alphaHash)
	}
	// 同一 scope 的同一状态必须稳定。
	if StateHash(state) != betaHash {
		t.Fatal("the state hash must be stable")
	}
}

// TestFeedbackScenarioStateHashDiffersAcrossScopes 覆盖 F-06（场景级）：两个 scope
// 的同构 shadow 状态不能共享同一个哈希。
func TestFeedbackScenarioStateHashDiffersAcrossScopes(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	report := RunScenarios(scenarios)
	for _, result := range report.Scenarios {
		hashes := map[string]string{}
		for scope, state := range result.States {
			if previous, ok := hashes[state.StateHash]; ok && previous != scope {
				t.Errorf("%s: scopes %s and %s share the state hash %s", result.ID, previous, scope, state.StateHash)
			}
			hashes[state.StateHash] = scope
		}
	}
}

// TestScenarioTargetResolutionMatchesSharedResolver 覆盖 F-01：benchmark 的目标解析
// 必须与生产共用的 resolver 逐字一致。
func TestScenarioTargetResolutionMatchesSharedResolver(t *testing.T) {
	seed := []ScenarioEntry{
		{EntryID: "e_old", ContentHash: "hash_old", EntryVersion: 1, Scope: "project:proj-alpha",
			ProjectID: "proj-alpha", Ref: "docs/policy.md#~0", Doc: "docs/policy.md", Status: EntryStatusHistorical},
		{EntryID: "e_new", ContentHash: "hash_new", EntryVersion: 2, Scope: "project:proj-alpha",
			ProjectID: "proj-alpha", Ref: "docs/policy.md#~0", Doc: "docs/policy.md", Status: EntryStatusActive},
	}
	runtime, err := newScenarioRuntime(seed)
	if err != nil {
		t.Fatal(err)
	}
	event := Event{
		Op: OpFeedback, SchemaVersion: SchemaVersion, Type: TypeUp,
		TargetRefs: []TargetRef{{
			Ref: "docs/policy.md#~0", EntryID: "e_old", ContentHash: "hash_old",
			EntryVersion: 1, Scope: "project:proj-alpha", ProjectID: "proj-alpha", Doc: "docs/policy.md",
		}},
		FeedbackScope: "project:proj-alpha", EntityID: "ent-policy", Actor: "bench",
	}
	prepared, stepErr := prepareScenarioFeedback(event, runtime.candidates)
	if stepErr != nil {
		t.Fatalf("the scenario must admit the superseded entry: %v", stepErr)
	}
	direct, err := ResolveTarget(runtime.candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/policy.md#~0", Doc: "docs/policy.md", EntryID: "e_old",
		ContentHash: "hash_old", EntryVersion: 1, Scope: "project:proj-alpha",
		ProjectID: "proj-alpha", Type: TypeUp,
	})
	if err != nil {
		t.Fatalf("shared resolver: %v", err)
	}
	if !reflect.DeepEqual(prepared.TargetRefs, []TargetRef{direct}) {
		t.Fatalf("the scenario resolution must equal the shared resolver:\nscenario %+v\nshared   %+v",
			prepared.TargetRefs, direct)
	}
	if direct.EntryID != "e_old" {
		t.Fatalf("entry_id must win over ref: %+v", direct)
	}
}

// TestScenarioSupersededEntryIsProjectedAsStale 覆盖 F-01：已被 supersede 的 entry
// 进入事件后必须被投影为 STALE_BINDING / applied=false（而不是提前拒绝）。
func TestScenarioSupersededEntryIsProjectedAsStale(t *testing.T) {
	seed := []ScenarioEntry{
		{EntryID: "e_old", ContentHash: "hash_old", EntryVersion: 1, Scope: "project:proj-alpha",
			ProjectID: "proj-alpha", Ref: "docs/policy.md#~0", Doc: "docs/policy.md", Status: EntryStatusHistorical},
		{EntryID: "e_new", ContentHash: "hash_new", EntryVersion: 2, Scope: "project:proj-alpha",
			ProjectID: "proj-alpha", Ref: "docs/policy.md#~0", Doc: "docs/policy.md", Status: EntryStatusActive},
	}
	runtime, err := newScenarioRuntime(seed)
	if err != nil {
		t.Fatal(err)
	}
	result := runtime.appendEvent(Event{
		Op: OpFeedback, SchemaVersion: SchemaVersion, Type: TypeUp,
		TargetRefs: []TargetRef{{
			Ref: "docs/policy.md#~0", EntryID: "e_old", ContentHash: "hash_old",
			EntryVersion: 1, Scope: "project:proj-alpha", ProjectID: "proj-alpha", Doc: "docs/policy.md",
		}},
		FeedbackScope: "project:proj-alpha", EntityID: "ent-policy", Actor: "bench",
		IdempotencyKey: "stale-key",
	}, nil)
	if result.ErrorCode != "" {
		t.Fatalf("the superseded entry must not be rejected: %+v", result)
	}
	if result.Applied {
		t.Fatalf("the superseded entry must not be applied: %+v", result)
	}
	if len(result.ReasonCodes) != 1 || result.ReasonCodes[0] != ReasonStaleBinding {
		t.Fatalf("the superseded entry must be disclosed as STALE_BINDING: %+v", result)
	}
	if !result.StaleBinding || len(result.StaleSeqs) != 1 || result.StaleSeqs[0] != 1 {
		t.Fatalf("the stale sequence must be disclosed: %+v", result)
	}
}

// TestFeedbackScenarioDeterministicAcrossRuns 保证 v2 场景集重复运行逐字一致。
func TestFeedbackScenarioDeterministicAcrossRuns(t *testing.T) {
	scenarios := loadFeedbackScenarioV2Fixture(t)
	left := RunScenarios(scenarios)
	right := RunScenarios(scenarios)
	if !reflect.DeepEqual(left, right) {
		t.Fatal("the v2 benchmark must be deterministic")
	}
}
