package feedback

import (
	"errors"
	"fmt"
	"sort"

	"github.com/Yorha9e/qaq-agent/internal/events"
)

// ErrReplayMismatch is returned when request-time state metadata cannot be
// reproduced from the verified chain. Callers must fail closed.
var ErrReplayMismatch = errors.New("feedback: replay state mismatch")

// ErrReplayBadRequest reports an invalid replay request (for example an
// expected state version without a scope). It is a client error, not a
// chain/consistency failure.
var ErrReplayBadRequest = errors.New("feedback: replay bad request")

// Replay verifies the complete hash chain before applying any visibility or
// audit filter, then deterministically re-projects the visible event subset.
//
// When the re-projection cannot reproduce the request-time state, the report
// is returned with FailClosed=true and the detected mismatches; the error is
// returned alongside so callers still fail closed.
func Replay(records []Record, bindings map[string]Binding, filter ReplayFilter) (ReplayReport, error) {
	ordered := append([]Record(nil), records...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	links := make([]events.Link, len(ordered))
	for i, record := range ordered {
		links[i] = events.Link{Seq: record.Seq, Payload: record.Payload, PrevHash: record.PrevHash, Hash: record.Hash}
	}
	if err := events.Verify(links); err != nil {
		// A broken chain is an audit failure: the report must fail closed
		// instead of silently returning an empty (but "verified") timeline.
		return ReplayReport{
			ChainVerified: false,
			Items:         []TimelineItem{},
			States:        map[string]StateSummary{},
			FailClosed:    true,
			Mismatches: []ReplayMismatch{{
				Code:    ReasonChainMismatch,
				Message: "feedback event chain verification failed: " + err.Error(),
			}},
		}, fmt.Errorf("feedback: replay chain: %w", err)
	}

	allow := filter.AllowScope
	if allow == nil {
		allow = func(string) bool { return true }
	}
	visibleRecords := make([]Record, 0, len(ordered))
	for _, record := range ordered {
		scope := record.Event.FeedbackScope
		if record.Event.Op == OpFeedback && (record.Event.Legacy || record.Event.ScopeMarker == LegacyNoScope) {
			scope = ""
		}
		if allow(scope) {
			visibleRecords = append(visibleRecords, record)
		}
	}
	projection, err := Project(visibleRecords, bindings)
	if err != nil {
		return ReplayReport{}, err
	}
	return ReplayFromProjection(projection, filter)
}

// ReplayFromProjection builds the audit timeline from an already projected
// projection (the caller must have verified the chain beforehand).
//
// The projection may cover more scopes than the caller may see: the visibility
// predicate (filter.AllowScope) is applied to the scopes, their transitions and
// their projection issues. The projection is scope-local (a scope's state only
// depends on its own events), so the visible timeline is identical to
// re-projecting the visible subset — the caller can reuse an incrementally
// maintained projection instead of folding the whole chain again.
func ReplayFromProjection(projection *Projection, filter ReplayFilter) (ReplayReport, error) {
	if projection == nil {
		return ReplayReport{}, fmt.Errorf("feedback: replay: nil projection")
	}
	allow := filter.AllowScope
	if allow == nil {
		allow = func(string) bool { return true }
	}

	report := ReplayReport{
		ChainVerified: true, Items: []TimelineItem{}, States: map[string]StateSummary{},
		FailClosed: false, Mismatches: []ReplayMismatch{},
	}
	for _, issue := range projection.Issues {
		if issue.Code != ReasonStateHashMismatch {
			continue
		}
		if !allow(issue.Scope) {
			continue // 不可见 scope 的问题不外泄（与「先过滤再投影」口径一致）。
		}
		report.FailClosed = true
		report.Mismatches = append(report.Mismatches, ReplayMismatch{
			Scope: issue.Scope, Seq: issue.Seq, Code: issue.Code, Message: issue.Message,
		})
	}

	type scopedTransition struct {
		scope      string
		transition Transition
	}
	all := make([]scopedTransition, 0)
	scopes := make([]string, 0, len(projection.Scopes))
	for scope := range projection.Scopes {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		if !allow(scope) {
			continue
		}
		// The scope filter selects the audited scope: the returned states must
		// match the returned timeline items (both are scope-local).
		if filter.Scope != "" && scope != filter.Scope {
			continue
		}
		history := projection.Scopes[scope]
		state, _ := projection.StateFor(scope)
		report.States[scope] = StateSummary{StateVersion: state.StateVersion, DerivedFromSeq: state.DerivedFromSeq, StateHash: state.StateHash}
		for _, transition := range history.Transitions {
			all = append(all, scopedTransition{scope: scope, transition: transition})
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].transition.Seq != all[j].transition.Seq {
			return all[i].transition.Seq < all[j].transition.Seq
		}
		return all[i].scope < all[j].scope
	})

	appendItem := func(item TimelineItem) {
		if !matchesReplayFilter(item, filter) {
			return
		}
		if item.ReasonCodes == nil {
			item.ReasonCodes = []string{}
		}
		report.Items = append(report.Items, item)
	}
	for _, entry := range all {
		transition := entry.transition
		base := TimelineItem{
			Seq: transition.Seq, WallTs: transition.WallTs, Op: transition.Op, Type: transition.Type,
			Scope: transition.Scope, TraceID: transition.TraceID, Doc: transition.Doc,
			Docs: append([]string(nil), transition.Docs...), EntityID: transition.EntityID,
			Actor: transition.Actor, Reason: transition.Reason,
			ReasonCodes: append([]string(nil), transition.ReasonCodes...), Event: transition.Event,
		}
		if transition.Kind == OpFeedback {
			base.Kind = OpFeedback
			base.StateVersion = transition.StateVersion
			base.StateHash = transition.StateHash
			appendItem(base)
			if !containsReason(transition.ReasonCodes, ReasonStaleBinding) {
				stateItem := base
				stateItem.Kind = "state_transition"
				stateItem.Event = nil
				appendItem(stateItem)
			}
			continue
		}
		base.Kind = transition.Kind
		base.StateVersion = transition.StateVersion
		base.StateHash = transition.StateHash
		base.Verdict = transition.Verdict
		base.RollbackTo = transition.RollbackTo
		appendItem(base)
	}
	if allow("") {
		for _, transition := range projection.Legacy {
			item := TimelineItem{
				Kind: "legacy_feedback", Seq: transition.Seq, WallTs: transition.WallTs, Op: transition.Op,
				Type: transition.Type, TraceID: transition.TraceID, Actor: transition.Actor,
				Reason: transition.Reason, ReasonCodes: transition.ReasonCodes, Event: transition.Event,
			}
			appendItem(item)
		}
	}
	sort.SliceStable(report.Items, func(i, j int) bool {
		if report.Items[i].Seq != report.Items[j].Seq {
			return report.Items[i].Seq < report.Items[j].Seq
		}
		return replayKindOrder(report.Items[i].Kind) < replayKindOrder(report.Items[j].Kind)
	})

	if filter.Scope != "" {
		if state, ok := report.States[filter.Scope]; ok {
			if filter.HasExpectedStateVersion && filter.ExpectedStateVersion != state.StateVersion {
				report.FailClosed = true
				report.Mismatches = append(report.Mismatches, ReplayMismatch{
					Scope: filter.Scope, Code: ReasonStateHashMismatch,
					Message: fmt.Sprintf("state version mismatch: replay=%d expected=%d", state.StateVersion, filter.ExpectedStateVersion),
				})
			}
			if filter.ExpectedStateHash != "" && filter.ExpectedStateHash != state.StateHash {
				report.FailClosed = true
				report.Mismatches = append(report.Mismatches, ReplayMismatch{
					Scope: filter.Scope, Code: ReasonStateHashMismatch,
					Message: fmt.Sprintf("state hash mismatch: replay=%s expected=%s", state.StateHash, filter.ExpectedStateHash),
				})
			}
		} else if filter.HasExpectedStateVersion || filter.ExpectedStateHash != "" {
			report.FailClosed = true
			report.Mismatches = append(report.Mismatches, ReplayMismatch{
				Scope: filter.Scope, Code: ReasonStateHashMismatch,
				Message: "scope has no replayed state",
			})
		}
	} else if filter.HasExpectedStateVersion || filter.ExpectedStateHash != "" {
		return report, fmt.Errorf("%w: expected state replay requires scope", ErrReplayBadRequest)
	}
	if report.FailClosed {
		return report, fmt.Errorf("%w: %d mismatch(es) detected", ErrReplayMismatch, len(report.Mismatches))
	}
	return report, nil
}

// matchesReplayFilter applies the audit filters to one timeline item.
//
// The doc filter uses the FULL document set of the event: a feedback that
// touches two documents must keep its derived state_transition when the
// filter selects the second document (filtering on the first document only
// silently dropped the state transition).
func matchesReplayFilter(item TimelineItem, filter ReplayFilter) bool {
	if filter.Scope != "" && item.Scope != filter.Scope {
		return false
	}
	if filter.TraceID != "" && item.TraceID != filter.TraceID {
		return false
	}
	if filter.EntityID != "" && item.EntityID != filter.EntityID {
		return false
	}
	if filter.Doc != "" {
		if len(item.Docs) > 0 {
			matched := false
			for _, doc := range item.Docs {
				if doc == filter.Doc {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		} else if item.Event != nil {
			matched := false
			for _, doc := range EventDocs(*item.Event) {
				if doc == filter.Doc {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		} else if item.Doc != filter.Doc {
			return false
		}
	}
	return true
}

func replayKindOrder(kind string) int {
	switch kind {
	case OpFeedback, "legacy_feedback":
		return 0
	case "state_transition":
		return 1
	case OpFeedbackRegression:
		return 2
	case OpFeedbackRollback:
		return 3
	default:
		return 9
	}
}

func containsReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}
