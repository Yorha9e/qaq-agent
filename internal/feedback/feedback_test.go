package feedback

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/events"
)

const testScope = "project:proj-alpha"

// testBindings indexes the CURRENT entries by (scope, ref) — the same shape
// the server/CLI build from the store.
func testBindings() map[string]Binding {
	return BuildBindings([]EntrySnapshot{
		{EntryID: "e_1", ContentHash: "hash_1", EntryVersion: 1, Scope: testScope, ProjectID: "proj-alpha", Ref: "docs/a.md#S~0", Doc: "docs/a.md", Status: EntryStatusActive},
		{EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2, Scope: testScope, ProjectID: "proj-alpha", Ref: "docs/b.md#S~0", Doc: "docs/b.md", Status: EntryStatusActive},
	})
}

func testTarget() TargetRef {
	return TargetRef{Ref: "docs/a.md#S~0", EntryID: "e_1", ContentHash: "hash_1", EntryVersion: 1, Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/a.md"}
}

func feedbackEvent(seq int64, typ string) Event {
	return Event{
		Op: OpFeedback, SchemaVersion: SchemaVersion, Type: typ, FeedbackScope: testScope,
		TargetRefs: []TargetRef{testTarget()}, EntityID: "ent-timeout", TraceID: "trace-1",
		Actor: "alice", Timestamp: seq * 1000,
	}
}

func projectEvents(t *testing.T, items []Event) *Projection {
	t.Helper()
	records := make([]Record, 0, len(items))
	for i, event := range items {
		records = append(records, Record{Seq: int64(i + 1), WallTs: event.Timestamp, Actor: event.Actor, Event: event})
	}
	projection, err := Project(records, testBindings())
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	return projection
}

func TestFiveFeedbackSemantics(t *testing.T) {
	tests := []struct {
		typ          string
		reputation   int
		count        int
		review       string
		liveness     string
		cacheEpoch   int64
		invalidation bool
		corrections  int
		gaps         int
	}{
		{typ: TypeUp, reputation: 5, count: 1, review: ReviewNone},
		{typ: TypeConfirm, reputation: 10, count: 1, review: ReviewNone},
		{typ: TypeDown, reputation: -10, count: 0, review: ReviewPending, cacheEpoch: 1, invalidation: true},
		{typ: TypeCorrection, review: ReviewNone, liveness: LivenessStale, cacheEpoch: 1, invalidation: true, corrections: 1},
		{typ: TypeGap, review: ReviewNone, gaps: 1},
	}
	for _, tc := range tests {
		t.Run(tc.typ, func(t *testing.T) {
			event := feedbackEvent(1, tc.typ)
			if tc.typ == TypeCorrection {
				event.CorrectionKind = CorrectionSupersede
				event.CorrectionContent = "new rule"
			}
			if tc.typ == TypeConfirm {
				event.ExpectedAction = "A3"
			}
			projection := projectEvents(t, []Event{event})
			state, _ := projection.StateFor(testScope)
			if state.AppliedToRuntime || state.Mode != "shadow_would_be" {
				t.Fatalf("shadow boundary violated: %+v", state)
			}
			if state.CacheEpoch != tc.cacheEpoch || state.InvalidationRequired != tc.invalidation {
				t.Fatalf("cache semantics wrong: epoch=%d invalidation=%v", state.CacheEpoch, state.InvalidationRequired)
			}
			if tc.typ == TypeGap {
				if len(state.Gaps) != tc.gaps || len(state.Refs) != 0 || len(state.Entities) != 0 {
					t.Fatalf("gap must only register: %+v", state)
				}
				return
			}
			ref := state.Refs[testTarget().Ref]
			if ref == nil {
				t.Fatalf("missing ref state: %+v", state)
			}
			if ref.Reputation != tc.reputation || ref.FeedbackCount != tc.count || ref.Review != tc.review || ref.WouldBeLiveness != tc.liveness || len(ref.Corrections) != tc.corrections {
				t.Fatalf("ref semantics wrong: %+v", ref)
			}
			entity := state.Entities["ent-timeout"]
			if entity == nil || entity.Reputation != tc.reputation || entity.FeedbackCount != tc.count || entity.Review != tc.review || entity.WouldBeLiveness != tc.liveness {
				t.Fatalf("entity semantics wrong: %+v", entity)
			}
			if tc.typ == TypeConfirm && !reflect.DeepEqual(ref.ExpectedActions, []string{"A3"}) {
				t.Fatalf("confirm must record expected action: %+v", ref.ExpectedActions)
			}
		})
	}
}

func TestReputationClamp(t *testing.T) {
	items := make([]Event, 0, 400)
	for i := 0; i < 200; i++ {
		event := feedbackEvent(int64(i+1), TypeUp)
		event.TargetRefs = nil // entity-only feedback still needs a ref by contract; use a valid ref below
		event.TargetRefs = []TargetRef{testTarget()}
		items = append(items, event)
	}
	for i := 0; i < 200; i++ {
		items = append(items, feedbackEvent(int64(201+i), TypeDown))
	}
	state, _ := projectEvents(t, items).StateFor(testScope)
	if got := state.Refs[testTarget().Ref].Reputation; got != -500 {
		t.Fatalf("reputation must clamp to -500, got %d", got)
	}
	if got := state.Entities["ent-timeout"].Reputation; got != -500 {
		t.Fatalf("entity reputation must clamp to -500, got %d", got)
	}
}

func TestCorrectionRequiresContentAndKind(t *testing.T) {
	event := feedbackEvent(1, TypeCorrection)
	if err := ValidateEvent(event); err == nil {
		t.Fatal("correction without content/kind must fail")
	}
	event.CorrectionContent = "replacement"
	if err := ValidateEvent(event); err == nil {
		t.Fatal("correction without kind must fail")
	}
	event.CorrectionKind = "unknown"
	if err := ValidateEvent(event); err == nil {
		t.Fatal("unknown correction kind must fail")
	}
	event.CorrectionKind = CorrectionConflict
	if err := ValidateEvent(event); err != nil {
		t.Fatalf("valid conflict correction rejected: %v", err)
	}
}

func TestConflictCorrectionRecordsWouldBePair(t *testing.T) {
	event := feedbackEvent(1, TypeCorrection)
	event.CorrectionKind = CorrectionConflict
	event.CorrectionContent = "two conflicting rules"
	event.TargetRefs = append(event.TargetRefs, TargetRef{
		Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2,
		Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md",
	})
	state, _ := projectEvents(t, []Event{event}).StateFor(testScope)
	correction := state.Refs[testTarget().Ref].Corrections[0]
	want := []string{"docs/a.md#S~0", "docs/b.md#S~0"}
	if correction.Kind != CorrectionConflict || !reflect.DeepEqual(correction.Refs, want) {
		t.Fatalf("conflict pair missing from would-be correction: %+v", correction)
	}
}

func TestGapDoesNotChangeReputationReviewOrLiveness(t *testing.T) {
	base := projectEvents(t, []Event{feedbackEvent(1, TypeUp)})
	before, _ := base.StateFor(testScope)
	gap := feedbackEvent(2, TypeGap)
	gap.TargetRefs = []TargetRef{{Ref: "docs/missing.md#~0", Scope: testScope, Doc: "docs/missing.md"}}
	afterProjection := projectEvents(t, []Event{feedbackEvent(1, TypeUp), gap})
	after, _ := afterProjection.StateFor(testScope)
	if !reflect.DeepEqual(before.Refs, after.Refs) || !reflect.DeepEqual(before.Entities, after.Entities) {
		t.Fatalf("gap changed feedback state:\nbefore=%+v\nafter=%+v", before, after)
	}
	if before.CacheEpoch != after.CacheEpoch || before.InvalidationRequired != after.InvalidationRequired {
		t.Fatal("gap changed cache/invalidation state")
	}
	if len(after.Gaps) != 1 || after.Gaps[0].Refs[0] != "docs/missing.md#~0" {
		t.Fatalf("gap registration missing: %+v", after.Gaps)
	}
}

func TestCanonicalIdempotencyKeyStable(t *testing.T) {
	left := feedbackEvent(1, TypeUp)
	left.TargetRefs = append(left.TargetRefs, TargetRef{Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2, Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md"})
	right := left
	right.Timestamp = 999999
	right.TargetRefs = []TargetRef{left.TargetRefs[1], left.TargetRefs[0]}
	leftKey, err := CanonicalIdempotencyKey(left)
	if err != nil {
		t.Fatal(err)
	}
	rightKey, err := CanonicalIdempotencyKey(right)
	if err != nil {
		t.Fatal(err)
	}
	if leftKey != rightKey || len(leftKey) != 64 {
		t.Fatalf("canonical key unstable: %s != %s", leftKey, rightKey)
	}
	right.Content = "different"
	changedKey, _ := CanonicalIdempotencyKey(right)
	if changedKey == leftKey {
		t.Fatal("different request must have different canonical key")
	}
}

// TestCanonicalIdempotencyKeyDistinguishesActors 覆盖 P1-02：同一张卡片/同一条
// trace 上两个不同身份的投票是**两条**请求，不能被幂等吞掉。
func TestCanonicalIdempotencyKeyDistinguishesActors(t *testing.T) {
	alice := feedbackEvent(1, TypeUp)
	alice.Actor = "alice"
	bob := feedbackEvent(1, TypeUp)
	bob.Actor = "bob"

	aliceKey, err := CanonicalIdempotencyKey(alice)
	if err != nil {
		t.Fatal(err)
	}
	bobKey, err := CanonicalIdempotencyKey(bob)
	if err != nil {
		t.Fatal(err)
	}
	if aliceKey == bobKey {
		t.Fatalf("different actors must not share an idempotency key: %s", aliceKey)
	}
	// 同一身份重放同一请求 → 仍是同一把钥匙（幂等）。
	retry := alice
	retry.Timestamp = 42
	retryKey, err := CanonicalIdempotencyKey(retry)
	if err != nil {
		t.Fatal(err)
	}
	if retryKey != aliceKey {
		t.Fatalf("same actor retry must keep the same key: %s != %s", retryKey, aliceKey)
	}
}

func TestFoldDeterministic(t *testing.T) {
	items := []Event{feedbackEvent(1, TypeUp), feedbackEvent(2, TypeConfirm), feedbackEvent(3, TypeDown)}
	left := projectEvents(t, items)
	right := projectEvents(t, items)
	leftState, _ := left.StateFor(testScope)
	rightState, _ := right.StateFor(testScope)
	if !reflect.DeepEqual(leftState, rightState) {
		t.Fatalf("fold not deterministic:\n%+v\n%+v", leftState, rightState)
	}
	leftJSON, _ := json.Marshal(leftState)
	rightJSON, _ := json.Marshal(rightState)
	if string(leftJSON) != string(rightJSON) {
		t.Fatal("canonical state JSON differs for identical sequence")
	}
}

func TestRollbackRestoresHistoricalHash(t *testing.T) {
	items := []Event{feedbackEvent(1, TypeUp), feedbackEvent(2, TypeConfirm)}
	beforeRollback := projectEvents(t, items)
	target, _ := beforeRollback.HistoryFor(testScope, 1)
	rollback := Event{Op: OpFeedbackRollback, SchemaVersion: SchemaVersion, FeedbackScope: testScope, RollbackTo: 1, Actor: "alice"}
	after := projectEvents(t, append(items, rollback))
	state, _ := after.StateFor(testScope)
	if state.StateVersion != 1 || state.StateHash != target.StateHash {
		t.Fatalf("rollback hash mismatch: got version=%d hash=%s want version=1 hash=%s", state.StateVersion, state.StateHash, target.StateHash)
	}
	if _, ok := after.HistoryFor(testScope, 2); !ok {
		t.Fatal("rollback must preserve historical audit versions")
	}
}

func TestStaleBindingExitsGateInput(t *testing.T) {
	event := feedbackEvent(1, TypeUp)
	bindings := testBindings()
	binding := bindings[BindingKey(testScope, "docs/a.md#S~0")]
	binding.ContentHash = "new-hash"
	bindings[BindingKey(testScope, "docs/a.md#S~0")] = binding
	projection, err := Project([]Record{{Seq: 1, Event: event}}, bindings)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := projection.StateFor(testScope)
	if state.StateVersion != 0 || len(state.Refs) != 0 || !projection.HasStaleBinding(testScope) {
		t.Fatalf("stale binding must not project: %+v stale=%v", state, projection.HasStaleBinding(testScope))
	}
	result := EvaluateGate(GateInput{StaleBinding: true})
	if result.Verdict != VerdictFail || !containsReason(result.Reasons, ReasonStaleBinding) {
		t.Fatalf("stale binding must fail gate: %+v", result)
	}
}

// TestStaleBindingDetectsReingestAtSameRef 覆盖 P1-01：反馈之后同一个 ref 被
// 重新 ingest / entryEdit（新的 entry id + 新 content hash + 新版本，旧行降级为
// 历史结论仍在表里），按 ref 查当前条目才能发现绑定已过期。
func TestStaleBindingDetectsReingestAtSameRef(t *testing.T) {
	event := feedbackEvent(1, TypeUp)

	// 重新 ingest：同一个 ref 上现在是新的条目（active，version 2）。
	reingested := BuildBindings([]EntrySnapshot{
		{EntryID: "e_1", ContentHash: "hash_1", EntryVersion: 1, Scope: testScope, ProjectID: "proj-alpha", Ref: "docs/a.md#S~0", Doc: "docs/a.md", Status: EntryStatusHistorical},
		{EntryID: "e_9", ContentHash: "hash_9", EntryVersion: 2, Scope: testScope, ProjectID: "proj-alpha", Ref: "docs/a.md#S~0", Doc: "docs/a.md", Status: EntryStatusActive},
	})
	projection, err := Project([]Record{{Seq: 1, Event: event}}, reingested)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := projection.StateFor(testScope)
	if state.StateVersion != 0 || len(state.Refs) != 0 {
		t.Fatalf("stale binding must not project into state: %+v", state)
	}
	if !projection.HasStaleBinding(testScope) {
		t.Fatal("re-ingest at the same ref must be detected as a stale binding")
	}
	history := projection.Scopes[testScope]
	if len(history.StaleSeqs) != 1 || history.StaleSeqs[0] != 1 {
		t.Fatalf("stale seq must be recorded: %+v", history.StaleSeqs)
	}
	if len(history.Transitions) != 1 || !containsReason(history.Transitions[0].ReasonCodes, ReasonStaleBinding) {
		t.Fatalf("stale transition must stay in the audit with STALE_BINDING: %+v", history.Transitions)
	}
	// 过期反馈必须退出回归门输入。
	if result := EvaluateGate(GateInput{StaleBinding: projection.HasStaleBinding(testScope)}); result.Verdict != VerdictFail {
		t.Fatalf("stale binding must exit the gate input: %+v", result)
	}

	// 未变更的条目不得被误判为 stale。
	unchanged, err := Project([]Record{{Seq: 1, Event: event}}, testBindings())
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.HasStaleBinding(testScope) {
		t.Fatal("unchanged binding must not be stale")
	}
}

func fullMetrics() Metrics {
	m := Metric{Num: 8, Den: 10}
	bad := Metric{Num: 1, Den: 10}
	return Metrics{
		Questions: 10, GT: m, CurrentRecall: m, MachineOK: m, A0: m, A3: m, A4: m,
		CrossTalk: bad, OutDomain: bad, Noise: bad, InPlaceUnused: bad,
	}
}

func TestGatePassAndRegressions(t *testing.T) {
	baseline := fullMetrics()
	candidate := fullMetrics()
	pass := EvaluateGate(GateInput{Baseline: baseline, Candidate: candidate})
	if pass.Verdict != VerdictPass || !pass.ShadowValidated || pass.AppliedToRuntime {
		t.Fatalf("identical frozen metrics must pass: %+v", pass)
	}

	candidate.GT.Num = 7
	fail := EvaluateGate(GateInput{Baseline: baseline, Candidate: candidate})
	if fail.Verdict != VerdictFail || fail.ShadowValidated || !containsReason(fail.Reasons, "metric_regressed:GT") {
		t.Fatalf("GT regression must fail: %+v", fail)
	}
	candidate = fullMetrics()
	candidate.CrossTalk.Num = 2
	fail = EvaluateGate(GateInput{Baseline: baseline, Candidate: candidate})
	if fail.Verdict != VerdictFail || !containsReason(fail.Reasons, "metric_increased:CrossTalk") {
		t.Fatalf("CrossTalk increase must fail: %+v", fail)
	}
}

func TestGateCoreDiffAndDenominators(t *testing.T) {
	metrics := fullMetrics()
	fail := EvaluateGate(GateInput{Baseline: metrics, Candidate: metrics, CoreDiffCount: 1})
	if fail.Verdict != VerdictFail || !containsReason(fail.Reasons, "core_diff_count_nonzero:1") {
		t.Fatalf("core diff must fail: %+v", fail)
	}
	candidate := metrics
	candidate.GT.Den = 11
	fail = EvaluateGate(GateInput{Baseline: metrics, Candidate: candidate})
	if fail.Verdict != VerdictFail || !containsReason(fail.Reasons, "metric_denominator_mismatch:GT") {
		t.Fatalf("denominator mismatch must fail: %+v", fail)
	}
	candidate = metrics
	candidate.Questions = 9
	fail = EvaluateGate(GateInput{Baseline: metrics, Candidate: candidate})
	if fail.Verdict != VerdictFail || !containsReason(fail.Reasons, "questions_mismatch:10!=9") {
		t.Fatalf("question mismatch must fail: %+v", fail)
	}
}

func TestGateZeroDenominatorRules(t *testing.T) {
	metrics := fullMetrics()
	metrics.GT = Metric{}
	candidate := metrics
	if result := EvaluateGate(GateInput{Baseline: metrics, Candidate: candidate}); result.Verdict != VerdictPass {
		t.Fatalf("0/0 on both arms must pass: %+v", result)
	}
	candidate.GT.Num = 1
	result := EvaluateGate(GateInput{Baseline: metrics, Candidate: candidate})
	if result.Verdict != VerdictFail {
		t.Fatalf("nonzero numerator with zero denominator must fail: %+v", result)
	}
	if !containsReason(result.Reasons, "metric_zero_denominator_nonzero:GT") {
		t.Fatalf("the zero denominator rule must stay reachable: %+v", result)
	}
}

// TestGateInvalidCountRule 覆盖 num>den 的非法计数（分母非零时）。
func TestGateInvalidCountRule(t *testing.T) {
	metrics := fullMetrics()
	candidate := metrics
	candidate.GT.Num = candidate.GT.Den + 1
	result := EvaluateGate(GateInput{Baseline: metrics, Candidate: candidate})
	if result.Verdict != VerdictFail || !containsReason(result.Reasons, "metric_invalid:GT") {
		t.Fatalf("an invalid count must fail: %+v", result)
	}
}

func chainRecords(t *testing.T, items []Event) []Record {
	t.Helper()
	records := make([]Record, 0, len(items))
	prev := events.GenesisHash
	for i, event := range items {
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		seq := int64(i + 1)
		hash := events.Hash(string(payload), prev)
		records = append(records, Record{Seq: seq, WallTs: event.Timestamp, Actor: event.Actor, Payload: string(payload), PrevHash: prev, Hash: hash, Event: event})
		prev = hash
	}
	return records
}

func TestReplayChainVerificationAndFiltering(t *testing.T) {
	first := feedbackEvent(1, TypeUp)
	second := feedbackEvent(2, TypeConfirm)
	second.TraceID = "trace-2"
	second.EntityID = "ent-other"
	second.TargetRefs = []TargetRef{{Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2, Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md"}}
	records := chainRecords(t, []Event{first, second})
	report, err := Replay(records, testBindings(), ReplayFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.ChainVerified || len(report.Items) != 4 {
		t.Fatalf("replay must verify and emit feedback/state pairs: %+v", report)
	}
	filtered, err := Replay(records, testBindings(), ReplayFilter{TraceID: "trace-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Items) != 2 || filtered.Items[0].Kind != OpFeedback || filtered.Items[1].Kind != "state_transition" {
		t.Fatalf("trace filter wrong: %+v", filtered.Items)
	}
	byDoc, err := Replay(records, testBindings(), ReplayFilter{Doc: "docs/b.md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byDoc.Items) != 2 || byDoc.Items[0].Doc != "docs/b.md" {
		t.Fatalf("doc filter wrong: %+v", byDoc.Items)
	}

	tampered := append([]Record(nil), records...)
	tampered[1].Payload = `{"op":"feedback","type":"down"}`
	if _, err := Replay(tampered, testBindings(), ReplayFilter{}); err == nil {
		t.Fatal("tampered chain must fail closed")
	}
}

// TestReplayTamperedChainFailsClosed 覆盖 F-03：链被篡改时重放必须 fail-closed
// （chain_verified=false + 明细），而不是返回一条「看起来正常」的时间线。
func TestReplayTamperedChainFailsClosed(t *testing.T) {
	records := chainRecords(t, []Event{feedbackEvent(1, TypeUp)})

	tamperedHash := append([]Record(nil), records...)
	tamperedHash[0].Hash = strings.Repeat("f", 64)
	report, err := Replay(tamperedHash, testBindings(), ReplayFilter{})
	if err == nil {
		t.Fatal("a tampered hash must fail closed")
	}
	if report.ChainVerified {
		t.Fatal("a tampered chain must not be reported as verified")
	}
	if !report.FailClosed {
		t.Fatal("a tampered chain must fail closed")
	}
	if len(report.Mismatches) == 0 || report.Mismatches[0].Code != ReasonChainMismatch {
		t.Fatalf("the chain mismatch must be disclosed: %+v", report.Mismatches)
	}

	tamperedPrev := append([]Record(nil), records...)
	tamperedPrev[0].PrevHash = strings.Repeat("e", 64)
	report, err = Replay(tamperedPrev, testBindings(), ReplayFilter{})
	if err == nil {
		t.Fatal("a tampered prev_hash must fail closed")
	}
	if report.ChainVerified || !report.FailClosed {
		t.Fatalf("a tampered prev_hash must fail closed: %+v", report)
	}
}

func TestReplayExpectedStateHashMismatchFailsClosed(t *testing.T) {
	records := chainRecords(t, []Event{feedbackEvent(1, TypeUp)})
	_, err := Replay(records, testBindings(), ReplayFilter{Scope: testScope, ExpectedStateHash: strings.Repeat("0", 64)})
	if !errors.Is(err, ErrReplayMismatch) {
		t.Fatalf("expected hash mismatch must fail closed, got %v", err)
	}
	projection := projectEvents(t, []Event{feedbackEvent(1, TypeUp)})
	state, _ := projection.StateFor(testScope)
	report, err := Replay(records, testBindings(), ReplayFilter{
		Scope: testScope, ExpectedStateHash: state.StateHash,
		ExpectedStateVersion: 1, HasExpectedStateVersion: true,
	})
	if err != nil || !report.ChainVerified {
		t.Fatalf("matching request-time hash must replay: report=%+v err=%v", report, err)
	}
}

// ---- P1-03: 增量历史（结构共享） ----

func scaleRecords(t *testing.T, count int) ([]Record, map[string]Binding) {
	t.Helper()
	entries := make([]EntrySnapshot, 0, count)
	for i := 0; i < count; i++ {
		doc := fmt.Sprintf("docs/doc-%04d.md", i)
		entries = append(entries, EntrySnapshot{
			EntryID: fmt.Sprintf("e_%04d", i), ContentHash: fmt.Sprintf("hash_%04d", i),
			EntryVersion: 1, Scope: testScope, ProjectID: "proj-alpha",
			Ref: doc + "#S~0", Doc: doc, Status: EntryStatusActive,
		})
	}
	bindings := BuildBindings(entries)
	records := make([]Record, 0, count)
	for i := 0; i < count; i++ {
		doc := fmt.Sprintf("docs/doc-%04d.md", i)
		event := Event{
			Op: OpFeedback, SchemaVersion: SchemaVersion, Type: TypeUp, FeedbackScope: testScope,
			TargetRefs: []TargetRef{{
				Ref: doc + "#S~0", EntryID: fmt.Sprintf("e_%04d", i),
				ContentHash: fmt.Sprintf("hash_%04d", i), EntryVersion: 1,
				Scope: testScope, ProjectID: "proj-alpha", Doc: doc,
			}},
			EntityID: fmt.Sprintf("ent-%04d", i), TraceID: "trace-scale",
			Actor: "alice", Timestamp: int64(i + 1),
		}
		records = append(records, Record{Seq: int64(i + 1), WallTs: event.Timestamp, Actor: event.Actor, Event: event})
	}
	return records, bindings
}

// TestProjectScaleKeepsHistoryIncremental 覆盖 P1-03：每个版本深拷贝全量 state
// 是 O(N^2)（1000 refs × 1000 版本 = 百万级 ref 副本，GB 级内存）。
// 现在每个版本只保留相对父版本的增量，历史状态按需物化。
func TestProjectScaleKeepsHistoryIncremental(t *testing.T) {
	const count = 1000
	records, bindings := scaleRecords(t, count)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	projection, err := Project(records, bindings)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	history := projection.Scopes[testScope]
	if history == nil {
		t.Fatal("missing scope history")
	}
	if len(history.History) != 1 {
		t.Fatalf("history must not keep a full state copy per version: %d materialized snapshots", len(history.History))
	}
	deltas := 0
	for _, node := range history.nodes {
		deltas += len(node.refs)
	}
	if deltas != count {
		t.Fatalf("delta chain must hold one touched ref per version: got %d want %d", deltas, count)
	}
	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if growth > 64<<20 {
		t.Fatalf("projection retained %d bytes for %d refs/versions (must stay far below a full copy per version)", growth, count)
	}
	if elapsed > 60*time.Second {
		t.Fatalf("projection of %d refs took %s", count, elapsed)
	}
	t.Logf("scale: %d refs/versions, retained %d KiB, elapsed %s", count, growth>>10, elapsed)
}

// TestRollbackToHistoricalVersionAfterManyEvents 覆盖 P1-03 的另一半：改成增量
// 历史后，回滚到任意历史版本必须仍然得到**逐字一致**的 hash。
func TestRollbackToHistoricalVersionAfterManyEvents(t *testing.T) {
	const count = 200
	records, bindings := scaleRecords(t, count)
	projection, err := Project(records, bindings)
	if err != nil {
		t.Fatal(err)
	}
	history := projection.Scopes[testScope]
	if history == nil {
		t.Fatal("missing scope history")
	}
	// 记录第 100 个版本的 hash（增量折叠时的确定值）。
	var wantHash string
	for _, transition := range history.Transitions {
		if transition.StateVersion == 100 {
			wantHash = transition.StateHash
		}
	}
	if wantHash == "" {
		t.Fatal("missing recorded hash for version 100")
	}
	materialized, ok := projection.HistoryFor(testScope, 100)
	if !ok {
		t.Fatal("historical version 100 must be materializable")
	}
	if materialized.StateHash != wantHash || materialized.StateVersion != 100 {
		t.Fatalf("materialized history mismatch: hash=%s want=%s version=%d", materialized.StateHash, wantHash, materialized.StateVersion)
	}

	// 回滚事件：回到版本 100 后，活动状态的 hash 必须等于目标历史版本。
	rollback := Event{Op: OpFeedbackRollback, SchemaVersion: SchemaVersion, FeedbackScope: testScope, RollbackTo: 100, Actor: "alice"}
	withRollback := append(append([]Record(nil), records...), Record{Seq: int64(count + 1), Event: rollback})
	after, err := Project(withRollback, bindings)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := after.StateFor(testScope)
	if state.StateVersion != 100 || state.StateHash != wantHash {
		t.Fatalf("rollback must restore the exact historical hash: version=%d hash=%s want version=100 hash=%s", state.StateVersion, state.StateHash, wantHash)
	}
	if len(state.Refs) != 100 {
		t.Fatalf("rolled back state must contain exactly the historical refs: %d", len(state.Refs))
	}
}

// ---- P2-05: filtered view 的 hash 与全 scope hash 必须分开 ----

func TestFilterStateKeepsFullScopeHashAndAddsViewHash(t *testing.T) {
	items := []Event{feedbackEvent(1, TypeUp)}
	projection := projectEvents(t, items)
	state, _ := projection.StateFor(testScope)

	view := FilterState(state, testTarget().Ref, "")
	if view.StateHash != state.StateHash {
		t.Fatalf("filtered view must keep the canonical full-scope hash: got %s want %s", view.StateHash, state.StateHash)
	}
	if view.ViewHash == "" {
		t.Fatal("filtered view must expose a view_hash")
	}
	if len(view.Refs) != 1 {
		t.Fatalf("filtered view must only contain the requested ref: %+v", view.Refs)
	}
	// 未过滤时 view hash == 全 scope hash。
	full := FilterState(state, "", "")
	if full.ViewHash != full.StateHash {
		t.Fatalf("unfiltered view hash must equal the scope hash: view=%s scope=%s", full.ViewHash, full.StateHash)
	}
	// 过滤到另一个 ref 时 view hash 必须不同，但 scope hash 不变。
	other := feedbackEvent(2, TypeUp)
	other.TargetRefs = []TargetRef{{Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2, Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md"}}
	twoRefs := projectEvents(t, []Event{feedbackEvent(1, TypeUp), other})
	twoState, _ := twoRefs.StateFor(testScope)
	viewA := FilterState(twoState, "docs/a.md#S~0", "")
	viewB := FilterState(twoState, "docs/b.md#S~0", "")
	if viewA.StateHash != viewB.StateHash {
		t.Fatal("both views must expose the same full-scope hash")
	}
	if viewA.ViewHash == viewB.ViewHash {
		t.Fatal("different views must have different view hashes")
	}
}

// ---- P2-07: 按第二个 doc 过滤时不得丢 state_transition ----

func TestReplayDocFilterKeepsStateTransitionForSecondDoc(t *testing.T) {
	first := feedbackEvent(1, TypeUp)
	second := feedbackEvent(2, TypeConfirm)
	second.TargetRefs = append(second.TargetRefs, TargetRef{
		Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2,
		Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md",
	})
	records := chainRecords(t, []Event{first, second})
	report, err := Replay(records, testBindings(), ReplayFilter{Doc: "docs/b.md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Items) != 2 {
		t.Fatalf("doc filter must keep the feedback item and its state transition: %+v", report.Items)
	}
	if report.Items[0].Kind != OpFeedback || report.Items[1].Kind != "state_transition" {
		t.Fatalf("unexpected timeline kinds: %+v", report.Items)
	}
	if len(report.Items[1].Docs) != 2 {
		t.Fatalf("state transition must keep the full doc set: %+v", report.Items[1].Docs)
	}
}

// ---- P2-08: expected_state_version 没有 scope → 400（不是 500） ----

func TestReplayExpectedStateVersionWithoutScopeIsBadRequest(t *testing.T) {
	records := chainRecords(t, []Event{feedbackEvent(1, TypeUp)})
	_, err := Replay(records, testBindings(), ReplayFilter{ExpectedStateVersion: 1, HasExpectedStateVersion: true})
	if !errors.Is(err, ErrReplayBadRequest) {
		t.Fatalf("expected-state replay without scope must be a bad request, got %v", err)
	}
	if errors.Is(err, ErrReplayMismatch) {
		t.Fatal("a bad request must not be reported as a replay mismatch")
	}
	_, err = Replay(records, testBindings(), ReplayFilter{ExpectedStateHash: strings.Repeat("0", 64)})
	if !errors.Is(err, ErrReplayBadRequest) {
		t.Fatalf("expected-hash replay without scope must be a bad request, got %v", err)
	}
}

// ---- F-04: scope 过滤后 Replay.States 必须与时间线同口径 ----

func TestReplayScopeFilterRestrictsReportedStates(t *testing.T) {
	other := feedbackEvent(2, TypeDown)
	other.FeedbackScope = "project:proj-beta"
	other.TargetRefs = []TargetRef{{
		Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2,
		Scope: "project:proj-beta", ProjectID: "proj-beta", Doc: "docs/b.md",
	}}
	bindings := BuildBindings([]EntrySnapshot{
		{EntryID: "e_1", ContentHash: "hash_1", EntryVersion: 1, Scope: testScope, ProjectID: "proj-alpha", Ref: "docs/a.md#S~0", Doc: "docs/a.md", Status: EntryStatusActive},
		{EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2, Scope: "project:proj-beta", ProjectID: "proj-beta", Ref: "docs/b.md#S~0", Doc: "docs/b.md", Status: EntryStatusActive},
	})
	records := chainRecords(t, []Event{feedbackEvent(1, TypeUp), other})

	all, err := Replay(records, bindings, ReplayFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.States) != 2 {
		t.Fatalf("an unfiltered replay must report both scopes: %+v", all.States)
	}

	scoped, err := Replay(records, bindings, ReplayFilter{Scope: testScope})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped.States) != 1 {
		t.Fatalf("a scope filtered replay must report only the selected scope: %+v", scoped.States)
	}
	if _, ok := scoped.States[testScope]; !ok {
		t.Fatalf("the selected scope must be reported: %+v", scoped.States)
	}
	for _, item := range scoped.Items {
		if item.Scope != testScope {
			t.Fatalf("a scope filtered replay must only return items of that scope: %+v", scoped.Items)
		}
	}
}

// ---- P2-12: fail_closed 必须真的置位并列出 mismatch ----

func TestReplayReportFailClosedListsMismatches(t *testing.T) {
	event := feedbackEvent(1, TypeUp)
	event.StateHash = strings.Repeat("a", 64)
	records := chainRecords(t, []Event{event})
	report, err := Replay(records, testBindings(), ReplayFilter{})
	if err == nil {
		t.Fatal("state hash mismatch must fail closed")
	}
	if !errors.Is(err, ErrReplayMismatch) {
		t.Fatalf("expected replay mismatch, got %v", err)
	}
	if !report.FailClosed {
		t.Fatal("fail_closed must be set when a mismatch is detected")
	}
	if len(report.Mismatches) == 0 {
		t.Fatal("mismatches must be reported")
	}
	if report.Mismatches[0].Code != ReasonStateHashMismatch || report.Mismatches[0].Seq != 1 {
		t.Fatalf("unexpected mismatch detail: %+v", report.Mismatches[0])
	}

	clean, err := Replay(chainRecords(t, []Event{feedbackEvent(1, TypeUp)}), testBindings(), ReplayFilter{})
	if err != nil {
		t.Fatalf("consistent replay must succeed: %v", err)
	}
	if clean.FailClosed || len(clean.Mismatches) != 0 {
		t.Fatalf("consistent replay must not fail closed: %+v", clean)
	}
}
