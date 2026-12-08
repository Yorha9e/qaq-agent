package feedback

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

func compareStepExpectation(expected StepExpectation, observed StepResult) []string {
	reasons := []string{}
	compareString := func(name, want, got string) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %q got %q", name, want, got))
		}
	}
	compareBool := func(name string, want, got bool) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %t got %t", name, want, got))
		}
	}
	compareInt64 := func(name string, want, got int64) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %d got %d", name, want, got))
		}
	}
	compareString("error_code", expected.ErrorCode, observed.ErrorCode)
	if expected.ErrorContains != "" && !strings.Contains(observed.Error, expected.ErrorContains) {
		reasons = append(reasons, fmt.Sprintf("error: expected substring %q got %q", expected.ErrorContains, observed.Error))
	}
	compareBool("appended", expected.Appended, observed.Appended)
	compareBool("applied", expected.Applied, observed.Applied)
	compareBool("idempotent", expected.Idempotent, observed.Idempotent)
	compareInt64("seq", expected.Seq, observed.Seq)
	compareInt64("state_version", expected.StateVersion, observed.StateVersion)
	if !slices.Equal(expected.ReasonCodes, observed.ReasonCodes) {
		reasons = append(reasons, fmt.Sprintf("reason_codes: expected %v got %v", expected.ReasonCodes, observed.ReasonCodes))
	}
	compareString("verdict", expected.Verdict, observed.Verdict)
	compareBool("stale_binding", expected.StaleBinding, observed.StaleBinding)
	if !slices.Equal(expected.StaleSeqs, observed.StaleSeqs) {
		reasons = append(reasons, fmt.Sprintf("stale_seqs: expected %v got %v", expected.StaleSeqs, observed.StaleSeqs))
	}
	return reasons
}

func compareExpectedState(scope string, expected ExpectedState, actual State, stale bool) []string {
	reasons := []string{}
	compareInt64 := func(name string, want, got int64) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %d got %d", name, want, got))
		}
	}
	compareBool := func(name string, want, got bool) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %t got %t", name, want, got))
		}
	}
	compareInt := func(name string, want, got int) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %d got %d", name, want, got))
		}
	}
	compareString := func(name, want, got string) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("%s: expected %q got %q", name, want, got))
		}
	}

	if actual.Scope != scope {
		compareString("scope", scope, actual.Scope)
	}
	compareInt64("state_version", expected.StateVersion, actual.StateVersion)
	compareInt64("derived_from_seq", expected.DerivedFromSeq, actual.DerivedFromSeq)
	compareInt64("cache_epoch", expected.CacheEpoch, actual.CacheEpoch)
	compareBool("invalidation_required", expected.InvalidationRequired, actual.InvalidationRequired)
	compareBool("shadow_validated", expected.ShadowValidated, actual.ShadowValidated)
	compareBool("applied_to_runtime", expected.AppliedToRuntime, actual.AppliedToRuntime)
	compareBool("stale_binding", expected.StaleBinding, stale)
	compareInt("ref_count", expected.RefCount, len(actual.Refs))
	compareInt("entity_count", expected.EntityCount, len(actual.Entities))
	compareInt("gap_count", expected.GapCount, len(actual.Gaps))
	if hash := StateHash(actual); hash != actual.StateHash {
		reasons = append(reasons, fmt.Sprintf("state_hash: recomputed %s got %s", hash, actual.StateHash))
	}

	refKeys := sortedExpectedRefKeys(expected.Refs)
	for _, ref := range refKeys {
		want := expected.Refs[ref]
		got, ok := actual.Refs[ref]
		if !ok || got == nil {
			reasons = append(reasons, fmt.Sprintf("ref %s: missing", ref))
			continue
		}
		reasons = append(reasons, compareExpectedRef(ref, want, got)...)
	}
	entityKeys := sortedExpectedEntityKeys(expected.Entities)
	for _, entity := range entityKeys {
		want := expected.Entities[entity]
		got, ok := actual.Entities[entity]
		if !ok || got == nil {
			reasons = append(reasons, fmt.Sprintf("entity %s: missing", entity))
			continue
		}
		reasons = append(reasons, compareExpectedEntity(entity, want, got)...)
	}
	if len(expected.Gaps) != len(actual.Gaps) {
		reasons = append(reasons, fmt.Sprintf("gaps: expected %d got %d", len(expected.Gaps), len(actual.Gaps)))
	} else {
		for i := range expected.Gaps {
			want := expected.Gaps[i]
			got := actual.Gaps[i]
			if !slices.Equal(want.Refs, got.Refs) {
				reasons = append(reasons, fmt.Sprintf("gaps[%d].refs: expected %v got %v", i, want.Refs, got.Refs))
			}
			compareString(fmt.Sprintf("gaps[%d].entity_id", i), want.EntityID, got.EntityID)
			compareString(fmt.Sprintf("gaps[%d].fact_key", i), want.FactKey, got.FactKey)
			compareString(fmt.Sprintf("gaps[%d].reason", i), want.Reason, got.Reason)
			compareString(fmt.Sprintf("gaps[%d].trace_id", i), want.TraceID, got.TraceID)
			compareString(fmt.Sprintf("gaps[%d].doc", i), want.Doc, got.Doc)
			compareInt64(fmt.Sprintf("gaps[%d].seq", i), want.Seq, got.Seq)
		}
	}
	return reasons
}

func compareExpectedRef(ref string, expected ExpectedRef, actual *RefState) []string {
	reasons := []string{}
	compareString := func(name, want, got string) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("ref %s %s: expected %q got %q", ref, name, want, got))
		}
	}
	compareInt := func(name string, want, got int) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("ref %s %s: expected %d got %d", ref, name, want, got))
		}
	}
	compareInt64 := func(name string, want, got int64) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("ref %s %s: expected %d got %d", ref, name, want, got))
		}
	}
	compareString("entry_id", expected.EntryID, actual.EntryID)
	compareString("content_hash", expected.ContentHash, actual.ContentHash)
	compareInt("entry_version", expected.EntryVersion, actual.EntryVersion)
	compareInt("reputation", expected.Reputation, actual.Reputation)
	compareInt("feedback_count", expected.FeedbackCount, actual.FeedbackCount)
	compareString("review", expected.Review, actual.Review)
	compareString("would_be_liveness", expected.WouldBeLiveness, actual.WouldBeLiveness)
	if !slices.Equal(expected.ExpectedActions, actual.ExpectedActions) {
		reasons = append(reasons, fmt.Sprintf("ref %s expected_actions: expected %v got %v", ref, expected.ExpectedActions, actual.ExpectedActions))
	}
	compareInt("correction_count", len(expected.Corrections), len(actual.Corrections))
	if len(expected.Corrections) == len(actual.Corrections) {
		for i := range expected.Corrections {
			want := expected.Corrections[i]
			got := actual.Corrections[i]
			compareString(fmt.Sprintf("corrections[%d].kind", i), want.Kind, got.Kind)
			compareString(fmt.Sprintf("corrections[%d].content", i), want.Content, got.Content)
			if !slices.Equal(want.Refs, got.Refs) {
				reasons = append(reasons, fmt.Sprintf("ref %s corrections[%d].refs: expected %v got %v", ref, i, want.Refs, got.Refs))
			}
			compareInt64(fmt.Sprintf("corrections[%d].seq", i), want.Seq, got.Seq)
		}
	}
	compareInt64("last_seq", expected.LastSeq, actual.LastSeq)
	return reasons
}

func compareExpectedEntity(entity string, expected ExpectedEntity, actual *EntityState) []string {
	reasons := []string{}
	compareString := func(name, want, got string) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("entity %s %s: expected %q got %q", entity, name, want, got))
		}
	}
	compareInt := func(name string, want, got int) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("entity %s %s: expected %d got %d", entity, name, want, got))
		}
	}
	compareInt64 := func(name string, want, got int64) {
		if want != got {
			reasons = append(reasons, fmt.Sprintf("entity %s %s: expected %d got %d", entity, name, want, got))
		}
	}
	compareInt("reputation", expected.Reputation, actual.Reputation)
	compareInt("feedback_count", expected.FeedbackCount, actual.FeedbackCount)
	compareString("review", expected.Review, actual.Review)
	compareString("would_be_liveness", expected.WouldBeLiveness, actual.WouldBeLiveness)
	if !slices.Equal(expected.ExpectedActions, actual.ExpectedActions) {
		reasons = append(reasons, fmt.Sprintf("entity %s expected_actions: expected %v got %v", entity, expected.ExpectedActions, actual.ExpectedActions))
	}
	compareInt("correction_count", len(expected.Corrections), len(actual.Corrections))
	if len(expected.Corrections) == len(actual.Corrections) {
		for i := range expected.Corrections {
			want := expected.Corrections[i]
			got := actual.Corrections[i]
			compareString(fmt.Sprintf("corrections[%d].kind", i), want.Kind, got.Kind)
			compareString(fmt.Sprintf("corrections[%d].content", i), want.Content, got.Content)
			if !slices.Equal(want.Refs, got.Refs) {
				reasons = append(reasons, fmt.Sprintf("entity %s corrections[%d].refs: expected %v got %v", entity, i, want.Refs, got.Refs))
			}
			compareInt64(fmt.Sprintf("corrections[%d].seq", i), want.Seq, got.Seq)
		}
	}
	compareInt64("last_seq", expected.LastSeq, actual.LastSeq)
	return reasons
}

func sortedExpectedRefKeys(values map[string]ExpectedRef) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedExpectedEntityKeys(values map[string]ExpectedEntity) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (r *scenarioRuntime) checkReplay(expected ReplayExpectation) ScenarioReplayResult {
	result := ScenarioReplayResult{Name: expected.Name, Reasons: []string{}}
	filter := ReplayFilter{
		Scope: expected.Filter.Scope, TraceID: expected.Filter.TraceID,
		Doc: expected.Filter.Doc, EntityID: expected.Filter.EntityID,
	}
	if expected.RestrictVisibility {
		visible := make(map[string]bool, len(expected.VisibleScopes))
		for _, scope := range expected.VisibleScopes {
			visible[scope] = true
		}
		filter.AllowScope = func(scope string) bool { return visible[scope] }
	}
	report, err := Replay(r.records, r.bindings, filter)
	result.Report = report
	if err != nil {
		if expected.FailClosed {
			// 预期的 fail-closed：重放返回错误正是断言的内容（链损坏 /
			// 记录哈希不一致 → 审计必须拒绝而不是给出「看起来正常」的时间线）。
			if !report.FailClosed {
				result.Reasons = append(result.Reasons, fmt.Sprintf("replay failed with an error but did not fail closed: %v", err))
			}
		} else {
			result.Reasons = append(result.Reasons, fmt.Sprintf("Replay returned error: %v", err))
		}
	} else if expected.FailClosed {
		result.Reasons = append(result.Reasons, "expected a fail-closed replay but the replay succeeded")
	}
	if report.ChainVerified != expected.ChainVerified {
		result.Reasons = append(result.Reasons, fmt.Sprintf("chain_verified: expected %t got %t", expected.ChainVerified, report.ChainVerified))
	}
	if report.FailClosed != expected.FailClosed {
		result.Reasons = append(result.Reasons, fmt.Sprintf("fail_closed: expected %t got %t", expected.FailClosed, report.FailClosed))
	}
	if !expected.FailClosed && len(report.Mismatches) != 0 {
		result.Reasons = append(result.Reasons, fmt.Sprintf("unexpected mismatches: %v", report.Mismatches))
	}
	if len(report.Items) != expected.ItemCount {
		result.Reasons = append(result.Reasons, fmt.Sprintf("item_count: expected %d got %d", expected.ItemCount, len(report.Items)))
	}
	if len(report.Items) == len(expected.Items) {
		for i := range expected.Items {
			want := expected.Items[i]
			got := report.Items[i]
			if want.Seq != got.Seq {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].seq: expected %d got %d", i, want.Seq, got.Seq))
			}
			if want.Kind != got.Kind {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].kind: expected %q got %q", i, want.Kind, got.Kind))
			}
			if want.Scope != got.Scope {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].scope: expected %q got %q", i, want.Scope, got.Scope))
			}
			if !slices.Equal(want.Docs, got.Docs) {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].docs: expected %v got %v", i, want.Docs, got.Docs))
			}
			if !slices.Equal(want.ReasonCodes, got.ReasonCodes) {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].reason_codes: expected %v got %v", i, want.ReasonCodes, got.ReasonCodes))
			}
			if want.StateVersion != got.StateVersion {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].state_version: expected %d got %d", i, want.StateVersion, got.StateVersion))
			}
			if want.Verdict != got.Verdict {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].verdict: expected %q got %q", i, want.Verdict, got.Verdict))
			}
			if want.RollbackTo != got.RollbackTo {
				result.Reasons = append(result.Reasons, fmt.Sprintf("items[%d].rollback_to: expected %d got %d", i, want.RollbackTo, got.RollbackTo))
			}
		}
	}

	if len(report.States) != len(expected.States) {
		result.Reasons = append(result.Reasons, fmt.Sprintf("state_count: expected %d got %d", len(expected.States), len(report.States)))
	}
	expectedScopes := make([]string, 0, len(expected.States))
	for scope := range expected.States {
		expectedScopes = append(expectedScopes, scope)
	}
	sort.Strings(expectedScopes)
	for _, scope := range expectedScopes {
		want := expected.States[scope]
		got, ok := report.States[scope]
		if !ok {
			result.Reasons = append(result.Reasons, fmt.Sprintf("state %s: missing", scope))
			continue
		}
		if want.StateVersion != got.StateVersion {
			result.Reasons = append(result.Reasons, fmt.Sprintf("state %s version: expected %d got %d", scope, want.StateVersion, got.StateVersion))
		}
		if want.DerivedFromSeq != got.DerivedFromSeq {
			result.Reasons = append(result.Reasons, fmt.Sprintf("state %s derived_from_seq: expected %d got %d", scope, want.DerivedFromSeq, got.DerivedFromSeq))
		}
	}

	if expected.MatchProjection {
		visible := scenarioVisibleScopes(r.projection, filter, expected.RestrictVisibility, expected.VisibleScopes)
		if len(report.States) != len(visible) {
			result.Reasons = append(result.Reasons, fmt.Sprintf("projection state_count: expected %d got %d", len(visible), len(report.States)))
		}
		for _, scope := range visible {
			state, _ := r.projection.StateFor(scope)
			got, ok := report.States[scope]
			if !ok {
				result.Reasons = append(result.Reasons, fmt.Sprintf("projection state %s: missing from replay", scope))
				continue
			}
			if got.StateVersion != state.StateVersion || got.DerivedFromSeq != state.DerivedFromSeq || got.StateHash != state.StateHash {
				result.Reasons = append(result.Reasons, fmt.Sprintf("projection state %s mismatch: replay=%+v projection=%+v", scope, got, StateSummary{
					StateVersion: state.StateVersion, DerivedFromSeq: state.DerivedFromSeq, StateHash: state.StateHash,
				}))
			}
		}
	}
	result.Consistent = len(result.Reasons) == 0
	return result
}

func scenarioVisibleScopes(projection *Projection, filter ReplayFilter, restrict bool, visibleScopes []string) []string {
	visibleSet := make(map[string]bool, len(visibleScopes))
	for _, scope := range visibleScopes {
		visibleSet[scope] = true
	}
	scopes := make([]string, 0, len(projection.Scopes))
	for scope := range projection.Scopes {
		if filter.Scope != "" && scope != filter.Scope {
			continue
		}
		if restrict && !visibleSet[scope] {
			continue
		}
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	return scopes
}

// checkRollback compares the state after the rollback with the snapshot that
// was captured BEFORE the rollback was folded (see
// scenarioRuntime.rollbackTargets). Deriving the target from the same fold
// that produced the rollback would make the assertion self-confirming: a
// broken fold would compare equal to itself.
//
// The comparison covers four independent dimensions: the state version, the
// state hash, the refs snapshot and the entities snapshot.
func (r *scenarioRuntime) checkRollback(expected RollbackExpectation) RollbackResult {
	result := RollbackResult{Scope: expected.Scope, ToVersion: expected.ToVersion}
	saved, ok := r.rollbackTargets[rollbackTargetKey(expected.Scope, expected.ToVersion)]
	if ok {
		result.TargetSaved = true
		result.TargetHash = saved.StateHash
		result.TargetStateVersion = saved.StateVersion
		result.TargetRefCount = len(saved.Refs)
		result.TargetEntityCount = len(saved.Entities)
	}
	actual, hasState := r.projection.StateFor(expected.Scope)
	if hasState {
		result.ActualHash = actual.StateHash
		result.ActualStateVersion = actual.StateVersion
		result.ActualRefCount = len(actual.Refs)
		result.ActualEntityCount = len(actual.Entities)
		result.RefDiffs = diffRefStates(saved.Refs, actual.Refs)
		result.EntityDiffs = diffEntityStates(saved.Entities, actual.Entities)
	}
	result.HashMatches = result.TargetSaved && result.TargetHash != "" && result.TargetHash == result.ActualHash
	result.StateVersionMatches = result.TargetSaved && result.TargetStateVersion == result.ActualStateVersion
	result.RefsMatch = result.TargetSaved && len(result.RefDiffs) == 0
	result.EntitiesMatch = result.TargetSaved && len(result.EntityDiffs) == 0
	return result
}

// verifyRollback asserts that the rollback restored the captured target.
//
// The verdict is computed from the captured snapshot, not from a flag that a
// scenario (or a runner) could hard-code: a rollback that restores the hash
// but not the state version (or not the refs/entities snapshot) fails the
// scenario, and the failure reasons are disclosed in the report.
func verifyRollback(expected RollbackExpectation, runtime *scenarioRuntime) (RollbackResult, []string) {
	result := runtime.checkRollback(expected)
	reasons := []string{}
	if !expected.HashMatches {
		reasons = append(reasons, "the scenario must declare hash_matches=true")
	}
	if !result.TargetSaved {
		reasons = append(reasons, "the rollback target snapshot was not captured before the rollback")
		return result, reasons
	}
	if !result.HashMatches {
		reasons = append(reasons, fmt.Sprintf("state hash mismatch: target=%s actual=%s", result.TargetHash, result.ActualHash))
	}
	if !result.StateVersionMatches {
		reasons = append(reasons, fmt.Sprintf("state version mismatch: target=%d actual=%d", result.TargetStateVersion, result.ActualStateVersion))
	}
	if expected.StateVersion > 0 && result.ActualStateVersion != expected.StateVersion {
		reasons = append(reasons, fmt.Sprintf("state version after rollback: expected %d got %d", expected.StateVersion, result.ActualStateVersion))
	}
	if !result.RefsMatch {
		reasons = append(reasons, fmt.Sprintf("the refs snapshot after the rollback differs from the captured target: %v", result.RefDiffs))
	}
	if !result.EntitiesMatch {
		reasons = append(reasons, fmt.Sprintf("the entities snapshot after the rollback differs from the captured target: %v", result.EntityDiffs))
	}
	return result, reasons
}

// diffRefStates compares two ref snapshots deterministically (nil-safe).
func diffRefStates(want map[string]*RefState, got map[string]*RefState) []string {
	diffs := []string{}
	for _, key := range sortedRefStateKeys(want) {
		expected := want[key]
		actual, ok := got[key]
		if expected == nil {
			continue
		}
		if !ok || actual == nil {
			diffs = append(diffs, fmt.Sprintf("ref %s: missing after the rollback", key))
			continue
		}
		if expected.EntryID != actual.EntryID || expected.ContentHash != actual.ContentHash ||
			expected.EntryVersion != actual.EntryVersion || expected.Reputation != actual.Reputation ||
			expected.FeedbackCount != actual.FeedbackCount || expected.Review != actual.Review ||
			expected.WouldBeLiveness != actual.WouldBeLiveness || expected.LastSeq != actual.LastSeq {
			diffs = append(diffs, fmt.Sprintf("ref %s: state differs after the rollback", key))
			continue
		}
		if !slices.Equal(expected.ExpectedActions, actual.ExpectedActions) {
			diffs = append(diffs, fmt.Sprintf("ref %s: expected_actions differ after the rollback", key))
		}
		if len(expected.Corrections) != len(actual.Corrections) {
			diffs = append(diffs, fmt.Sprintf("ref %s: corrections differ after the rollback", key))
			continue
		}
		for i := range expected.Corrections {
			left, right := expected.Corrections[i], actual.Corrections[i]
			if left.Kind != right.Kind || left.Content != right.Content || left.Seq != right.Seq ||
				!slices.Equal(left.Refs, right.Refs) {
				diffs = append(diffs, fmt.Sprintf("ref %s: correction %d differs after the rollback", key, i))
			}
		}
	}
	for _, key := range sortedRefStateKeys(got) {
		if _, ok := want[key]; !ok {
			diffs = append(diffs, fmt.Sprintf("ref %s: unexpected after the rollback", key))
		}
	}
	return diffs
}

// diffEntityStates compares two entity snapshots deterministically (nil-safe).
func diffEntityStates(want map[string]*EntityState, got map[string]*EntityState) []string {
	diffs := []string{}
	for _, key := range sortedEntityStateKeys(want) {
		expected := want[key]
		actual, ok := got[key]
		if expected == nil {
			continue
		}
		if !ok || actual == nil {
			diffs = append(diffs, fmt.Sprintf("entity %s: missing after the rollback", key))
			continue
		}
		if expected.Reputation != actual.Reputation || expected.FeedbackCount != actual.FeedbackCount ||
			expected.Review != actual.Review || expected.WouldBeLiveness != actual.WouldBeLiveness ||
			expected.LastSeq != actual.LastSeq {
			diffs = append(diffs, fmt.Sprintf("entity %s: state differs after the rollback", key))
			continue
		}
		if !slices.Equal(expected.ExpectedActions, actual.ExpectedActions) {
			diffs = append(diffs, fmt.Sprintf("entity %s: expected_actions differ after the rollback", key))
		}
		if len(expected.Corrections) != len(actual.Corrections) {
			diffs = append(diffs, fmt.Sprintf("entity %s: corrections differ after the rollback", key))
			continue
		}
		for i := range expected.Corrections {
			left, right := expected.Corrections[i], actual.Corrections[i]
			if left.Kind != right.Kind || left.Content != right.Content || left.Seq != right.Seq ||
				!slices.Equal(left.Refs, right.Refs) {
				diffs = append(diffs, fmt.Sprintf("entity %s: correction %d differs after the rollback", key, i))
			}
		}
	}
	for _, key := range sortedEntityStateKeys(got) {
		if _, ok := want[key]; !ok {
			diffs = append(diffs, fmt.Sprintf("entity %s: unexpected after the rollback", key))
		}
	}
	return diffs
}

func sortedRefStateKeys(values map[string]*RefState) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedEntityStateKeys(values map[string]*EntityState) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// RenderBenchmarkMarkdown renders the same deterministic report as JSON. The
// only wall-clock field is generated_at, supplied by the CLI.
func RenderBenchmarkMarkdown(report BenchmarkReport) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Feedback Shadow Scenario Benchmark")
	fmt.Fprintf(&b, "\n- schema_version: `%s`\n- generated_at: `%s`\n", report.SchemaVersion, report.GeneratedAt)
	fmt.Fprintf(&b, "- scenarios: `%d` (pass `%d`, fail `%d`)\n", report.ScenarioCount, report.Passed, report.Failed)
	fmt.Fprintf(&b, "- synthetic: `%t`\n- applied_to_runtime: `false`\n", report.Synthetic)
	fmt.Fprintln(&b, "- boundary: shadow only; no database, LLM, question truth, retrieval index, entry status, relation, or automatic action is changed")

	fmt.Fprintln(&b, "\n## Scenario summary")
	fmt.Fprintln(&b, "| scenario | category | pass | reason | state hashes | replay |")
	fmt.Fprintln(&b, "|---|---|---|---|---|---|")
	for _, scenario := range report.Scenarios {
		hashes := scenarioStateHashes(scenario)
		replay := scenarioReplaySummary(scenario)
		fmt.Fprintf(&b, "| %s | %s | %t | %s | %s | %s |\n",
			markdownCell(scenario.ID), markdownCell(scenario.Category), scenario.Pass,
			markdownCell(scenario.Reason), markdownCell(hashes), markdownCell(replay))
	}

	fmt.Fprintln(&b, "\n## Scenario details")
	for _, scenario := range report.Scenarios {
		fmt.Fprintf(&b, "\n### %s — %s\n\n- category: `%s`\n- reason: %s\n- applied_to_runtime: `false`\n",
			scenario.ID, map[bool]string{true: "PASS", false: "FAIL"}[scenario.Pass], scenario.Category, markdownCell(scenario.Reason))
		if len(scenario.Steps) > 0 {
			fmt.Fprintln(&b, "\n| step | action | pass | error | seq | state_version | state_hash | applied | idempotent | reasons |")
			fmt.Fprintln(&b, "|---|---|---|---|---|---|---|---|---|---|")
			for _, step := range scenario.Steps {
				fmt.Fprintf(&b, "| %s | %s | %t | %s | %d | %d | %s | %t | %t | %s |\n",
					markdownCell(step.ID), markdownCell(step.Action), step.Pass, markdownCell(step.ErrorCode),
					step.Seq, step.StateVersion, markdownCell(step.StateHash), step.Applied, step.Idempotent,
					markdownCell(strings.Join(step.ReasonCodes, ",")))
			}
		}
		if len(scenario.States) > 0 {
			fmt.Fprintln(&b, "\n- states:")
			for _, scope := range sortedStateKeys(scenario.States) {
				state := scenario.States[scope]
				fmt.Fprintf(&b, "  - `%s`: version=`%d` derived_from_seq=`%d` hash=`%s` refs=`%d` entities=`%d` gaps=`%d`\n",
					scope, state.StateVersion, state.DerivedFromSeq, state.StateHash, len(state.Refs), len(state.Entities), len(state.Gaps))
			}
		}
		for _, replay := range scenario.Replays {
			fmt.Fprintf(&b, "- replay `%s`: chain_verified=`%t` fail_closed=`%t` items=`%d` consistent=`%t`\n",
				replay.Name, replay.Report.ChainVerified, replay.Report.FailClosed, len(replay.Report.Items), replay.Consistent)
		}
		if scenario.Rollback != nil {
			fmt.Fprintf(&b, "- rollback: to_version=`%d` target_hash=`%s` actual_hash=`%s` hash_matches=`%t`\n",
				scenario.Rollback.ToVersion, scenario.Rollback.TargetHash, scenario.Rollback.ActualHash, scenario.Rollback.HashMatches)
		}
	}
	return b.String()
}

func scenarioStateHashes(scenario ScenarioResult) string {
	parts := make([]string, 0, len(scenario.States))
	for _, scope := range sortedStateKeys(scenario.States) {
		parts = append(parts, scope+"="+scenario.States[scope].StateHash)
	}
	return strings.Join(parts, "; ")
}

func scenarioReplaySummary(scenario ScenarioResult) string {
	parts := make([]string, 0, len(scenario.Replays))
	for _, replay := range scenario.Replays {
		parts = append(parts, fmt.Sprintf("%s:%t/%d", replay.Name, replay.Consistent, len(replay.Report.Items)))
	}
	return strings.Join(parts, "; ")
}

func sortedStateKeys(values map[string]State) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func markdownCell(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}
