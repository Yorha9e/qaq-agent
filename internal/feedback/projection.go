package feedback

import (
	"fmt"
	"sort"
	"strings"
)

// Fold is an alias for Project kept explicit in the public pure-function API.
func Fold(records []Record, bindings map[string]Binding) (*Projection, error) {
	return Project(records, bindings)
}

// Project folds records by seq. It is deterministic and does not mutate its
// inputs. A stale binding is retained in the audit transition but excluded from
// state changes and from a usable regression input.
//
// Memory discipline: every state version keeps only the incremental delta from
// its parent version (see scopeNode); the full state of a historical version is
// materialized on demand. Copying the whole state per version was O(N^2) in
// both time and memory.
func Project(records []Record, bindings map[string]Binding) (*Projection, error) {
	ordered := append([]Record(nil), records...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	projection := &Projection{
		Scopes: map[string]*ScopeHistory{},
		Legacy: []Transition{},
		Issues: []ProjectionIssue{},
	}
	for i := range ordered {
		record := &ordered[i]
		if i > 0 && record.Seq == ordered[i-1].Seq {
			return nil, fmt.Errorf("feedback: duplicate event seq %d", record.Seq)
		}
		if err := ApplyRecord(projection, *record, bindings); err != nil {
			return nil, err
		}
	}
	return projection, nil
}

// ApplyRecord applies one event record to an existing projection.
//
// It reuses the exact per-record semantics of Project, so an incrementally
// built projection is identical to a full fold of the same sequence.
//
// The caller must guarantee:
//   - record.Seq is strictly greater than every seq already applied;
//   - bindings still describe the CURRENT entries. A binding change (entry
//     edit / re-ingest) invalidates the whole projection: an earlier feedback
//     may have become stale (STALE_BINDING), so the history has to be
//     re-projected from scratch.
func ApplyRecord(projection *Projection, record Record, bindings map[string]Binding) error {
	if projection == nil {
		return fmt.Errorf("feedback: nil projection")
	}
	if record.Seq <= projection.lastSeq {
		return fmt.Errorf("feedback: record seq %d is not newer than the applied seq %d", record.Seq, projection.lastSeq)
	}
	if err := applyRecord(projection, record, bindings); err != nil {
		return err
	}
	projection.lastSeq = record.Seq
	return nil
}

func applyRecord(projection *Projection, record Record, bindings map[string]Binding) error {
	event := record.Event
	if event.Op != OpFeedback && event.Op != OpFeedbackRegression && event.Op != OpFeedbackRollback {
		return nil
	}
	if event.Actor == "" {
		event.Actor = record.Actor
	}
	if err := ValidateEvent(event); err != nil {
		return fmt.Errorf("feedback: seq=%d: %w", record.Seq, err)
	}
	if event.Op == OpFeedback && (event.Legacy || event.ScopeMarker == LegacyNoScope || event.FeedbackScope == "") {
		projection.Legacy = append(projection.Legacy, Transition{
			Kind: "legacy_feedback", Seq: record.Seq, WallTs: record.WallTs,
			Op: event.Op, Type: event.Type, TraceID: event.TraceID, Actor: event.Actor,
			Reason: event.Reason, ReasonCodes: []string{ReasonLegacyNoScope}, Event: cloneEvent(event),
		})
		return nil
	}

	history := projection.Scopes[event.FeedbackScope]
	if history == nil {
		history = newScopeHistory(event.FeedbackScope)
		projection.Scopes[event.FeedbackScope] = history
	}
	transition := Transition{
		Seq: record.Seq, WallTs: record.WallTs, Op: event.Op, Type: event.Type,
		Scope: event.FeedbackScope, TraceID: event.TraceID, EntityID: event.EntityID,
		Actor: event.Actor, Reason: event.Reason, ReasonCodes: []string{}, Event: cloneEvent(event),
	}
	if docs := EventDocs(event); len(docs) > 0 {
		transition.Doc = docs[0]
		transition.Docs = docs
	}

	switch event.Op {
	case OpFeedback:
		if (event.ExpectedStateVersionSet || event.ExpectedStateVersion > 0) && event.ExpectedStateVersion != history.State.StateVersion {
			return fmt.Errorf("feedback: seq=%d expected_state_version=%d current=%d", record.Seq, event.ExpectedStateVersion, history.State.StateVersion)
		}
		if staleFeedback(event, bindings) {
			history.StaleSeqs = append(history.StaleSeqs, record.Seq)
			// A stale binding removes this event's contribution from the
			// replayed state, so the request-time hashes recorded from this
			// point on are no longer comparable. The divergence is
			// disclosed by the STALE_BINDING transition instead of being
			// reported as an unexplained mismatch.
			history.staleDiverged = true
			transition.Kind = OpFeedback
			transition.ReasonCodes = []string{ReasonStaleBinding}
			transition.StateVersion = history.State.StateVersion
			transition.StateHash = history.State.StateHash
			transition.DerivedFromSeq = history.State.DerivedFromSeq
			history.Transitions = append(history.Transitions, transition)
			return nil
		}

		next, delta := history.applyFeedback(event, record.Seq)
		next.StateVersion = history.MaxVersion + 1
		next.DerivedFromSeq = record.Seq
		finalizeState(&next)
		history.commit(next, delta)
		transition.Kind = OpFeedback
		transition.StateVersion = next.StateVersion
		transition.StateHash = next.StateHash
		transition.DerivedFromSeq = next.DerivedFromSeq
		history.Transitions = append(history.Transitions, transition)
		projection.checkRecordedHash(history, event, record.Seq)

	case OpFeedbackRegression:
		if (event.ExpectedStateVersionSet || event.ExpectedStateVersion > 0) && event.ExpectedStateVersion != history.State.StateVersion {
			return fmt.Errorf("feedback: seq=%d expected_state_version=%d current=%d", record.Seq, event.ExpectedStateVersion, history.State.StateVersion)
		}
		result := EvaluateGate(GateInput{
			Baseline: *event.Baseline, Candidate: *event.Candidate,
			CoreDiffCount: event.CoreDiffCount, StaleBinding: event.StaleBinding,
		})
		if event.Verdict != "" && event.Verdict != result.Verdict {
			return fmt.Errorf("feedback: seq=%d regression verdict mismatch: recorded=%s computed=%s", record.Seq, event.Verdict, result.Verdict)
		}
		transition.Kind = OpFeedbackRegression
		transition.Verdict = result.Verdict
		transition.ReasonCodes = append([]string(nil), result.Reasons...)
		if result.Verdict == VerdictPass {
			next := history.State
			next.StateVersion = history.MaxVersion + 1
			next.DerivedFromSeq = record.Seq
			next.ShadowValidated = true
			next.InvalidationRequired = false
			finalizeState(&next)
			history.commit(next, stateDelta{})
		}
		transition.StateVersion = history.State.StateVersion
		transition.StateHash = history.State.StateHash
		transition.DerivedFromSeq = history.State.DerivedFromSeq
		history.Transitions = append(history.Transitions, transition)
		projection.checkRecordedHash(history, event, record.Seq)

	case OpFeedbackRollback:
		if (event.ExpectedStateVersionSet || event.ExpectedStateVersion > 0) && event.ExpectedStateVersion != history.State.StateVersion {
			return fmt.Errorf("feedback: seq=%d expected_state_version=%d current=%d", record.Seq, event.ExpectedStateVersion, history.State.StateVersion)
		}
		target, ok := history.materialize(event.RollbackTo)
		if !ok {
			return fmt.Errorf("feedback: seq=%d rollback target version %d not found", record.Seq, event.RollbackTo)
		}
		history.State = target
		transition.Kind = OpFeedbackRollback
		transition.RollbackTo = event.RollbackTo
		transition.StateVersion = history.State.StateVersion
		transition.StateHash = history.State.StateHash
		transition.DerivedFromSeq = history.State.DerivedFromSeq
		history.Transitions = append(history.Transitions, transition)
		projection.checkRecordedHash(history, event, record.Seq)
	}
	return nil
}

func newScopeHistory(scope string) *ScopeHistory {
	initial := newState(scope)
	finalizeState(&initial)
	return &ScopeHistory{
		State: initial, History: map[int64]State{0: cloneState(initial)},
		Transitions: []Transition{}, StaleSeqs: []int64{}, MaxVersion: 0,
		nodes: map[int64]*scopeNode{
			0: {version: 0, parent: -1, hash: initial.StateHash},
		},
		order: []int64{0},
	}
}

func newState(scope string) State {
	return State{
		SchemaVersion: SchemaVersion, Scope: scope, Mode: "shadow_would_be",
		StateVersion: 0, StateHash: "", CacheEpoch: 0, InvalidationRequired: false,
		ShadowValidated: false, AppliedToRuntime: false,
		Refs: map[string]*RefState{}, Entities: map[string]*EntityState{}, Gaps: []GapRecord{},
	}
}

// EmptyState returns the canonical version-zero state for a scope.
func EmptyState(scope string) State {
	state := newState(scope)
	finalizeState(&state)
	return state
}

func finalizeState(state *State) {
	if state.SchemaVersion == "" {
		state.SchemaVersion = SchemaVersion
	}
	if state.Mode == "" {
		state.Mode = "shadow_would_be"
	}
	state.AppliedToRuntime = false
	if state.Refs == nil {
		state.Refs = map[string]*RefState{}
	}
	if state.Entities == nil {
		state.Entities = map[string]*EntityState{}
	}
	if state.Gaps == nil {
		state.Gaps = []GapRecord{}
	}
	state.StateHash = StateHash(*state)
}

// ---- incremental version chain ----

// scopeNode is one state version stored as a delta from its parent version.
type scopeNode struct {
	version              int64
	parent               int64
	refs                 []refDelta
	entities             []entityDelta
	gaps                 []GapRecord
	hash                 string
	derivedFromSeq       int64
	cacheEpoch           int64
	invalidationRequired bool
	shadowValidated      bool
}

type refDelta struct {
	key   string
	value *RefState // nil = removed
}

type entityDelta struct {
	key   string
	value *EntityState // nil = removed
}

// stateDelta is the incremental change of a single state version.
type stateDelta struct {
	refs     []refDelta
	entities []entityDelta
	gaps     []GapRecord
}

// applyFeedback applies one feedback event to the live state and returns the
// resulting state plus the incremental delta of this version.
//
// Published ref/entity values are never mutated in place: a touched item is
// copied first, so historical versions keep their exact snapshot.
func (h *ScopeHistory) applyFeedback(event Event, seq int64) (State, stateDelta) {
	delta := stateDelta{}
	if h.State.Refs == nil {
		h.State.Refs = map[string]*RefState{}
	}
	if h.State.Entities == nil {
		h.State.Entities = map[string]*EntityState{}
	}
	refs := canonicalTargetRefs(event.TargetRefs)
	if event.Type == TypeGap {
		gap := GapRecord{
			Refs: []string{}, EntityID: event.EntityID, FactKey: event.FactKey,
			Reason: event.Reason, TraceID: event.TraceID, Seq: seq,
		}
		for _, ref := range refs {
			gap.Refs = append(gap.Refs, ref.Ref)
			if gap.Doc == "" {
				gap.Doc = ref.Doc
			}
		}
		h.State.Gaps = append(h.State.Gaps, gap)
		delta.gaps = append(delta.gaps, gap)
		return h.State, delta
	}

	if event.Type == TypeDown || event.Type == TypeCorrection {
		h.State.CacheEpoch++
		h.State.InvalidationRequired = true
	}
	h.State.ShadowValidated = false

	for _, target := range refs {
		updated := h.State.Refs[target.Ref]
		if updated == nil {
			updated = &RefState{
				Ref: target.Ref, EntryID: target.EntryID, ContentHash: target.ContentHash,
				EntryVersion: target.EntryVersion, Review: ReviewNone,
				ExpectedActions: []string{}, Corrections: []Correction{},
			}
		} else {
			updated = cloneRefState(updated)
		}
		applyReputation(updated, event, seq)
		h.State.Refs[target.Ref] = updated
		delta.refs = append(delta.refs, refDelta{key: target.Ref, value: updated})
	}

	if key := EntityKey(event); key != "" {
		updated := h.State.Entities[key]
		if updated == nil {
			updated = &EntityState{
				EntityID: event.EntityID, FactKey: event.FactKey, Review: ReviewNone,
				ExpectedActions: []string{}, Corrections: []Correction{},
			}
			if updated.EntityID == "" {
				updated.EntityID = key
			}
		} else {
			updated = cloneEntityState(updated)
		}
		applyReputation(updated, event, seq)
		h.State.Entities[key] = updated
		delta.entities = append(delta.entities, entityDelta{key: key, value: updated})
	}
	return h.State, delta
}

// commit publishes a new state version and records its incremental delta.
func (h *ScopeHistory) commit(next State, delta stateDelta) {
	parent := h.State.StateVersion
	h.State = next
	if next.StateVersion > h.MaxVersion {
		h.MaxVersion = next.StateVersion
	}
	if h.nodes == nil {
		h.nodes = map[int64]*scopeNode{}
	}
	node := &scopeNode{
		version: next.StateVersion, parent: parent,
		refs: delta.refs, entities: delta.entities, gaps: delta.gaps,
		hash: next.StateHash, derivedFromSeq: next.DerivedFromSeq,
		cacheEpoch: next.CacheEpoch, invalidationRequired: next.InvalidationRequired,
		shadowValidated: next.ShadowValidated,
	}
	h.nodes[next.StateVersion] = node
	h.order = append(h.order, next.StateVersion)
}

// materialize rebuilds the exact state of a historical version from the
// incremental version chain. The result is a fresh copy (callers may keep it).
func (h *ScopeHistory) materialize(version int64) (State, bool) {
	if h == nil {
		return State{}, false
	}
	if h.History == nil {
		h.History = map[int64]State{}
	}
	if cached, ok := h.History[version]; ok {
		return cloneState(cached), true
	}
	node, ok := h.nodes[version]
	if !ok {
		return State{}, false
	}
	chain := make([]*scopeNode, 0, 8)
	for current := node; current != nil; {
		chain = append(chain, current)
		if current.parent < 0 {
			break
		}
		parent, ok := h.nodes[current.parent]
		if !ok {
			break
		}
		current = parent
	}
	state := newState(h.State.Scope)
	for i := len(chain) - 1; i >= 0; i-- {
		current := chain[i]
		applyNodeDelta(&state, current)
		state.StateVersion = current.version
		state.DerivedFromSeq = current.derivedFromSeq
		state.CacheEpoch = current.cacheEpoch
		state.InvalidationRequired = current.invalidationRequired
		state.ShadowValidated = current.shadowValidated
	}
	finalizeState(&state)
	h.History[version] = cloneState(state)
	return state, true
}

func applyNodeDelta(state *State, node *scopeNode) {
	for _, delta := range node.refs {
		if delta.value == nil {
			delete(state.Refs, delta.key)
			continue
		}
		state.Refs[delta.key] = cloneRefState(delta.value)
	}
	for _, delta := range node.entities {
		if delta.value == nil {
			delete(state.Entities, delta.key)
			continue
		}
		state.Entities[delta.key] = cloneEntityState(delta.value)
	}
	if len(node.gaps) > 0 {
		state.Gaps = append(state.Gaps, cloneGaps(node.gaps)...)
	}
}

func applyReputation(target interface {
	applyReputationDelta(int)
	incrementFeedbackCount()
	setReview(string)
	setLiveness(string)
	setExpectedAction(string)
	addCorrection(Correction)
	setLastSeq(int64)
}, event Event, seq int64) {
	if event.Type == TypeUp || event.Type == TypeConfirm {
		target.incrementFeedbackCount()
	}
	switch event.Type {
	case TypeUp:
		target.applyReputationDelta(5)
	case TypeConfirm:
		target.applyReputationDelta(10)
		if event.ExpectedAction != "" {
			target.setExpectedAction(event.ExpectedAction)
		}
	case TypeDown:
		target.applyReputationDelta(-10)
		target.setReview(ReviewPending)
	case TypeCorrection:
		if event.CorrectionKind == CorrectionSupersede {
			target.setLiveness(LivenessStale)
		} else {
			target.setLiveness(LivenessConflict)
		}
		refs := make([]string, 0, len(event.TargetRefs))
		for _, ref := range canonicalTargetRefs(event.TargetRefs) {
			refs = append(refs, ref.Ref)
		}
		target.addCorrection(Correction{Kind: event.CorrectionKind, Content: event.CorrectionContent, Refs: refs, Seq: seq})
	}
	target.setLastSeq(seq)
}

func (s *RefState) applyReputationDelta(delta int) {
	s.Reputation = clampReputation(s.Reputation + delta)
}
func (s *RefState) incrementFeedbackCount() { s.FeedbackCount++ }
func (s *RefState) setReview(v string)      { s.Review = v }
func (s *RefState) setLiveness(v string)    { s.WouldBeLiveness = v }
func (s *RefState) setExpectedAction(v string) {
	s.ExpectedActions = addUniqueSorted(s.ExpectedActions, v)
}
func (s *RefState) setLastSeq(v int64)         { s.LastSeq = v }
func (s *RefState) addCorrection(v Correction) { s.Corrections = append(s.Corrections, v) }

func (s *EntityState) applyReputationDelta(delta int) {
	s.Reputation = clampReputation(s.Reputation + delta)
}
func (s *EntityState) incrementFeedbackCount() { s.FeedbackCount++ }
func (s *EntityState) setReview(v string)      { s.Review = v }
func (s *EntityState) setLiveness(v string)    { s.WouldBeLiveness = v }
func (s *EntityState) setExpectedAction(v string) {
	s.ExpectedActions = addUniqueSorted(s.ExpectedActions, v)
}
func (s *EntityState) setLastSeq(v int64)         { s.LastSeq = v }
func (s *EntityState) addCorrection(v Correction) { s.Corrections = append(s.Corrections, v) }

func canonicalTargetRefs(refs []TargetRef) []TargetRef {
	out := append([]TargetRef(nil), refs...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ref != out[j].Ref {
			return out[i].Ref < out[j].Ref
		}
		return out[i].EntryID < out[j].EntryID
	})
	n := 0
	for _, ref := range out {
		if n > 0 && out[n-1].Ref == ref.Ref && out[n-1].EntryID == ref.EntryID {
			continue
		}
		out[n] = ref
		n++
	}
	return out[:n]
}

// staleFeedback reports whether the recorded entry snapshot no longer matches
// the CURRENT entry bound to the same (scope, ref).
//
// The lookup is by ref, not by the entry id recorded in the event: a re-ingest
// or an entry edit replaces the entry at that ref with a new id/hash/version
// while the old row stays in the table as a historical conclusion. Comparing
// the recorded snapshot against the entry it was written for would never
// detect that change (STALE_BINDING was unreachable).
func staleFeedback(event Event, bindings map[string]Binding) bool {
	for _, target := range event.TargetRefs {
		if event.Type == TypeGap && target.EntryID == "" {
			continue
		}
		binding, ok := LookupBinding(bindings, event.FeedbackScope, target.Ref, target.EntryID)
		if !ok {
			return true
		}
		if binding.ContentHash != target.ContentHash || binding.EntryVersion != target.EntryVersion {
			return true
		}
		if target.EntryID != "" && binding.EntryID != target.EntryID {
			return true
		}
		if binding.Scope != event.FeedbackScope {
			return true
		}
		if target.Ref != "" && binding.Ref != "" && target.Ref != binding.Ref {
			return true
		}
	}
	return false
}

func (p *Projection) checkRecordedHash(history *ScopeHistory, event Event, seq int64) {
	if event.StateHash == "" {
		return
	}
	if history.staleDiverged {
		// The scope already diverged because of a stale binding: the recorded
		// hashes describe the state *including* the now-stale feedback, which
		// the replay deliberately excludes. Comparing them would report an
		// unexplained mismatch; the STALE_BINDING transition is the disclosed
		// reason.
		return
	}
	if event.StateHash != history.State.StateHash || (event.StateVersion > 0 && event.StateVersion != history.State.StateVersion) {
		p.Issues = append(p.Issues, ProjectionIssue{
			Scope: history.State.Scope, Seq: seq, Code: ReasonStateHashMismatch,
			Message: fmt.Sprintf("recorded state hash/version does not match deterministic replay"),
		})
	}
}

func cloneEvent(event Event) *Event {
	out := event
	out.TargetRefs = append([]TargetRef(nil), event.TargetRefs...)
	out.ReasonCodes = append([]string(nil), event.ReasonCodes...)
	if event.Baseline != nil {
		v := *event.Baseline
		out.Baseline = &v
	}
	if event.Candidate != nil {
		v := *event.Candidate
		out.Candidate = &v
	}
	return &out
}

func cloneState(state State) State {
	out := state
	out.Refs = make(map[string]*RefState, len(state.Refs))
	for key, value := range state.Refs {
		if value == nil {
			out.Refs[key] = nil
			continue
		}
		out.Refs[key] = cloneRefState(value)
	}
	out.Entities = make(map[string]*EntityState, len(state.Entities))
	for key, value := range state.Entities {
		if value == nil {
			out.Entities[key] = nil
			continue
		}
		out.Entities[key] = cloneEntityState(value)
	}
	if state.Gaps != nil {
		out.Gaps = cloneGaps(state.Gaps)
	} else {
		out.Gaps = nil
	}
	return out
}

func cloneRefState(value *RefState) *RefState {
	if value == nil {
		return nil
	}
	out := *value
	out.ExpectedActions = cloneStrings(value.ExpectedActions)
	out.Corrections = cloneCorrections(value.Corrections)
	return &out
}

func cloneEntityState(value *EntityState) *EntityState {
	if value == nil {
		return nil
	}
	out := *value
	out.ExpectedActions = cloneStrings(value.ExpectedActions)
	out.Corrections = cloneCorrections(value.Corrections)
	return &out
}

func cloneGaps(values []GapRecord) []GapRecord {
	if values == nil {
		return nil
	}
	out := make([]GapRecord, len(values))
	copy(out, values)
	for i := range out {
		out[i].Refs = cloneStrings(values[i].Refs)
	}
	return out
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func cloneCorrections(values []Correction) []Correction {
	if values == nil {
		return nil
	}
	out := make([]Correction, len(values))
	copy(out, values)
	for i := range out {
		out[i].Refs = cloneStrings(values[i].Refs)
	}
	return out
}

// FilterState returns a claims-safe ref/entity filtered view.
//
// StateHash stays the canonical FULL-SCOPE hash of the scope state (so a
// client can compare it with the hash recorded in the event chain), while
// ViewHash is the hash of the returned filtered view.
func FilterState(state State, ref, entityID string) State {
	out := cloneState(state)
	fullHash := state.StateHash
	if ref != "" {
		value := out.Refs[ref]
		out.Refs = map[string]*RefState{}
		if value != nil {
			out.Refs[ref] = value
		}
		gaps := make([]GapRecord, 0, len(out.Gaps))
		for _, gap := range out.Gaps {
			for _, gapRef := range gap.Refs {
				if gapRef == ref {
					gaps = append(gaps, gap)
					break
				}
			}
		}
		out.Gaps = gaps
	}
	if entityID != "" {
		value := out.Entities[entityID]
		out.Entities = map[string]*EntityState{}
		if value != nil {
			out.Entities[entityID] = value
		}
		gaps := make([]GapRecord, 0, len(out.Gaps))
		for _, gap := range out.Gaps {
			if gap.EntityID == entityID || gap.FactKey == entityID {
				gaps = append(gaps, gap)
			}
		}
		out.Gaps = gaps
	}
	finalizeState(&out)
	out.ViewHash = out.StateHash
	if fullHash == "" {
		fullHash = out.StateHash
	}
	out.StateHash = fullHash
	return out
}

// SyncTransitionEvent 把「提交后才知道」的最终元数据同步到投影里对应 seq 的
// transition。
//
// 场景：写路径先 ApplyRecord（此时事件还没有 state_version/state_hash/applied 与
// 事件墙钟），transition 克隆的是「提交前」的版本；append 成功后必须把最终元数据
// 同步回去，否则 warm cache 的 replay 内嵌 event / wall_ts 与「重建投影」的 replay
// 不一致（同一事件两种 JSON）。
//
// 只替换指针（不改写既有 Event 对象），因此此前已经返回给调用方的报告不受影响。
func (p *Projection) SyncTransitionEvent(scope string, seq int64, event Event, wallTs int64) {
	if p == nil {
		return
	}
	history := p.Scopes[scope]
	if history == nil {
		return
	}
	for i := range history.Transitions {
		if history.Transitions[i].Seq == seq {
			history.Transitions[i].Event = cloneEvent(event)
			if wallTs > 0 {
				history.Transitions[i].WallTs = wallTs
			}
			return
		}
	}
}

// HasStaleBinding reports whether any feedback in the scope was excluded from
// projection because its entry snapshot no longer matches.
func (p *Projection) HasStaleBinding(scope string) bool {
	history := p.Scopes[scope]
	return history != nil && len(history.StaleSeqs) > 0
}

// StateFor returns a copy of the active state for a scope.
func (p *Projection) StateFor(scope string) (State, bool) {
	history := p.Scopes[scope]
	if history == nil {
		return State{}, false
	}
	return cloneState(history.State), true
}

// HistoryFor returns a copy of a historical state for a scope. The state is
// materialized on demand from the incremental version chain.
func (p *Projection) HistoryFor(scope string, version int64) (State, bool) {
	history := p.Scopes[scope]
	if history == nil {
		return State{}, false
	}
	return history.materialize(version)
}

// HistoryVersions returns the known state versions of a scope in creation
// order (the root version 0 first).
func (p *Projection) HistoryVersions(scope string) []int64 {
	history := p.Scopes[scope]
	if history == nil {
		return nil
	}
	out := make([]int64, len(history.order))
	copy(out, history.order)
	return out
}

// NormalizeScope trims a scope after validating it.
func NormalizeScope(scope string) (string, error) {
	scope = strings.TrimSpace(scope)
	if err := ValidateScope(scope); err != nil {
		return "", err
	}
	return scope, nil
}
