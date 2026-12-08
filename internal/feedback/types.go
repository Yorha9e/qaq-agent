// Package feedback implements the deterministic, side-effect-free feedback
// shadow projection. It never reads a database, calls a network service, or
// mutates retrieval entries. Persistence and authorization live in store/server.
package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

const (
	SchemaVersion = "fb-v1"

	OpFeedback           = "feedback"
	OpFeedbackRegression = "feedback_regression"
	OpFeedbackRollback   = "feedback_rollback"

	LegacyNoScope = "LEGACY_NO_SCOPE"

	TypeUp         = "up"
	TypeDown       = "down"
	TypeCorrection = "correction"
	TypeGap        = "gap"
	TypeConfirm    = "confirm"

	CorrectionSupersede = "supersede"
	CorrectionConflict  = "conflict"

	ReviewPending = "PENDING_REVIEW"
	ReviewNone    = "NONE"

	LivenessStale    = "STALE"
	LivenessConflict = "CONFLICT"

	VerdictPass = "pass"
	VerdictFail = "fail"

	ReasonStaleBinding      = "STALE_BINDING"
	ReasonLegacyNoScope     = LegacyNoScope
	ReasonShadowDisabled    = "FEEDBACK_SHADOW_DISABLED"
	ReasonStateHashMismatch = "STATE_HASH_MISMATCH"
	ReasonChainMismatch     = "CHAIN_MISMATCH"
)

// TargetRef is the server-resolved entry snapshot bound to a feedback event.
// The hash and version are deliberately stored in the audit event so a later
// entry change can be detected instead of silently rewriting history.
type TargetRef struct {
	Ref          string `json:"ref"`
	EntryID      string `json:"entry_id,omitempty"`
	ContentHash  string `json:"content_hash,omitempty"`
	EntryVersion int    `json:"entry_version,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	Doc          string `json:"doc,omitempty"`
}

// Metric is an integer count metric. Zero denominators are valid only when both
// arms have Num == 0; the gate never divides by zero.
type Metric struct {
	Num int `json:"num"`
	Den int `json:"den"`
}

// Metrics is the frozen regression input contract from BUILD-CONTRACT §8.1.
type Metrics struct {
	Questions     int    `json:"questions"`
	GT            Metric `json:"gt"`
	CurrentRecall Metric `json:"current_recall"`
	MachineOK     Metric `json:"machine_ok"`
	A0            Metric `json:"a0"`
	A3            Metric `json:"a3"`
	A4            Metric `json:"a4"`
	CrossTalk     Metric `json:"cross_talk"`
	OutDomain     Metric `json:"out_domain"`
	Noise         Metric `json:"noise"`
	InPlaceUnused Metric `json:"in_place_unused"`
}

// Event is the canonical payload shared by feedback, regression, and rollback
// events. Fields not relevant to an op are omitted on the wire.
type Event struct {
	Op                string      `json:"op"`
	SchemaVersion     string      `json:"schema_version,omitempty"`
	TraceID           string      `json:"trace_id,omitempty"`
	Type              string      `json:"type,omitempty"`
	TargetRefs        []TargetRef `json:"target_refs,omitempty"`
	EntityID          string      `json:"entity_id,omitempty"`
	FactKey           string      `json:"fact_key,omitempty"`
	FeedbackScope     string      `json:"feedback_scope,omitempty"`
	ExpectedAction    string      `json:"expected_action,omitempty"`
	CorrectionContent string      `json:"correction_content,omitempty"`
	CorrectionKind    string      `json:"correction_kind,omitempty"`
	Reason            string      `json:"reason,omitempty"`
	Actor             string      `json:"actor,omitempty"`
	Timestamp         int64       `json:"timestamp,omitempty"`
	IdempotencyKey    string      `json:"idempotency_key,omitempty"`
	CorrelationID     string      `json:"correlation_id,omitempty"`
	Content           string      `json:"content,omitempty"`

	// Legacy requests keep their original four fields and are audit-only.
	Legacy      bool   `json:"legacy,omitempty"`
	ScopeMarker string `json:"scope_marker,omitempty"`

	ExpectedEntryVersion int   `json:"expected_entry_version,omitempty"`
	ExpectedStateVersion int64 `json:"expected_state_version,omitempty"`
	// Presence bits preserve an explicit JSON zero for idempotency and replay.
	ExpectedEntryVersionSet bool `json:"expected_entry_version_set,omitempty"`
	ExpectedStateVersionSet bool `json:"expected_state_version_set,omitempty"`

	// State metadata is computed before append so replay can compare the
	// request-time projection with a deterministic re-projection.
	StateVersion         int64    `json:"state_version,omitempty"`
	StateHash            string   `json:"state_hash,omitempty"`
	DerivedFromSeq       int64    `json:"derived_from_seq,omitempty"`
	Applied              bool     `json:"applied,omitempty"`
	ReasonCodes          []string `json:"reason_codes,omitempty"`
	CacheEpoch           int64    `json:"cache_epoch,omitempty"`
	InvalidationRequired bool     `json:"invalidation_required,omitempty"`
	ShadowValidated      bool     `json:"shadow_validated,omitempty"`

	Baseline  *Metrics `json:"baseline,omitempty"`
	Candidate *Metrics `json:"candidate,omitempty"`
	// BaselineSchemaVersion/CandidateSchemaVersion record the explicit
	// contract marker of each gate arm. They make the audit trail say which
	// gate-metrics schema the compared arms were written in.
	BaselineSchemaVersion  string `json:"baseline_schema_version,omitempty"`
	CandidateSchemaVersion string `json:"candidate_schema_version,omitempty"`
	CoreDiffCount          int    `json:"core_diff_count,omitempty"`
	Verdict                string `json:"verdict,omitempty"`
	StaleBinding           bool   `json:"stale_binding,omitempty"`
	RollbackTo             int64  `json:"rollback_to,omitempty"`
}

// Record is one persisted hash-chain link decoded by the storage adapter.
type Record struct {
	Seq      int64
	WallTs   int64
	Actor    string
	Payload  string
	PrevHash string
	Hash     string
	Event    Event
}

// Entry status ranks mirror the store entry statuses. They are duplicated here
// (instead of imported) so this package stays a pure function library.
const (
	EntryStatusActive     = "active"
	EntryStatusPending    = "pending"
	EntryStatusHistorical = "historical"
	EntryStatusDeprecated = "deprecated"
)

// EntrySnapshot is the minimal entry identity needed to build ref bindings.
type EntrySnapshot struct {
	EntryID      string
	ContentHash  string
	EntryVersion int
	Scope        string
	ProjectID    string
	Ref          string
	Doc          string
	Status       string
}

// Binding is the CURRENT entry snapshot used to detect stale feedback
// bindings.
//
// Bindings are indexed by (scope, ref) — NOT by the entry id the feedback was
// originally bound to. A feedback event keeps a snapshot of the entry it was
// written against; when that ref is later re-ingested/edited the *current*
// entry at the same ref has a different id/hash/version, and the recorded
// snapshot must be recognized as stale (STALE_BINDING) instead of silently
// comparing the entry against itself.
type Binding struct {
	EntryID      string
	ContentHash  string
	EntryVersion int
	Scope        string
	ProjectID    string
	Ref          string
	Doc          string
	Status       string
}

// BindingKey is the (scope, ref) index key of a binding.
func BindingKey(scope, ref string) string { return scope + "\x00" + ref }

// BuildBindings indexes entries by (scope, ref) and keeps the current entry
// for each ref: active > pending > historical > deprecated, then the highest
// version, then the lowest entry id (fully deterministic).
func BuildBindings(entries []EntrySnapshot) map[string]Binding {
	picked := make(map[string]EntrySnapshot, len(entries))
	for _, entry := range entries {
		if entry.Ref == "" {
			continue
		}
		key := BindingKey(entry.Scope, entry.Ref)
		current, ok := picked[key]
		if !ok || bindingBetter(entry, current) {
			picked[key] = entry
		}
	}
	out := make(map[string]Binding, len(picked))
	for key, entry := range picked {
		out[key] = Binding{
			EntryID: entry.EntryID, ContentHash: entry.ContentHash,
			EntryVersion: entry.EntryVersion, Scope: entry.Scope,
			ProjectID: entry.ProjectID, Ref: entry.Ref, Doc: entry.Doc,
			Status: entry.Status,
		}
	}
	return out
}

// bindingBetter reports whether candidate is the more current entry than
// current for the same ref.
func bindingBetter(candidate, current EntrySnapshot) bool {
	candidateRank, currentRank := entryStatusRank(candidate.Status), entryStatusRank(current.Status)
	if candidateRank != currentRank {
		return candidateRank < currentRank
	}
	if candidate.EntryVersion != current.EntryVersion {
		return candidate.EntryVersion > current.EntryVersion
	}
	return candidate.EntryID < current.EntryID
}

func entryStatusRank(status string) int {
	switch status {
	case EntryStatusActive:
		return 0
	case EntryStatusPending:
		return 1
	case EntryStatusHistorical:
		return 2
	default:
		return 3
	}
}

// LookupBinding resolves the current binding for (scope, ref).
//
// The entry-id fallback keeps callers that still index bindings by entry id
// working; the (scope, ref) index always wins when present.
func LookupBinding(bindings map[string]Binding, scope, ref, entryID string) (Binding, bool) {
	if len(bindings) == 0 {
		return Binding{}, false
	}
	if ref != "" {
		if binding, ok := bindings[BindingKey(scope, ref)]; ok {
			return binding, true
		}
	}
	if entryID != "" {
		if binding, ok := bindings[entryID]; ok {
			return binding, true
		}
	}
	return Binding{}, false
}

// RefState is shadow-only would-be state for one source ref.
type RefState struct {
	Ref             string       `json:"ref"`
	EntryID         string       `json:"entry_id,omitempty"`
	ContentHash     string       `json:"content_hash,omitempty"`
	EntryVersion    int          `json:"entry_version,omitempty"`
	Reputation      int          `json:"reputation"`
	FeedbackCount   int          `json:"feedback_count"`
	Review          string       `json:"review"`
	WouldBeLiveness string       `json:"would_be_liveness,omitempty"`
	ExpectedActions []string     `json:"expected_actions"`
	Corrections     []Correction `json:"corrections"`
	LastSeq         int64        `json:"last_seq"`
}

// EntityState aggregates shadow feedback at entity/fact granularity.
type EntityState struct {
	EntityID        string       `json:"entity_id"`
	FactKey         string       `json:"fact_key,omitempty"`
	Reputation      int          `json:"reputation"`
	FeedbackCount   int          `json:"feedback_count"`
	Review          string       `json:"review"`
	WouldBeLiveness string       `json:"would_be_liveness,omitempty"`
	ExpectedActions []string     `json:"expected_actions"`
	Corrections     []Correction `json:"corrections"`
	LastSeq         int64        `json:"last_seq"`
}

// Correction records a would-be action. It is never applied to relations or
// entries.status by this package or by the server shadow endpoints.
type Correction struct {
	Kind    string   `json:"kind"`
	Content string   `json:"content"`
	Refs    []string `json:"refs"`
	Seq     int64    `json:"seq"`
}

// GapRecord is registration only: it does not alter reputation/review/liveness.
type GapRecord struct {
	Refs     []string `json:"refs"`
	EntityID string   `json:"entity_id,omitempty"`
	FactKey  string   `json:"fact_key,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	TraceID  string   `json:"trace_id,omitempty"`
	Doc      string   `json:"doc,omitempty"`
	Seq      int64    `json:"seq"`
}

// State is the canonical scoped shadow state. StateHash is SHA256 of this
// structure with StateHash/ViewHash cleared, encoded as canonical JSON.
//
// StateHash is always the FULL-SCOPE hash of the scope state. When the state
// is returned as a filtered view (ref/entity), ViewHash carries the hash of
// the returned view so a client can tell "the scope moved" from "the view
// moved" without recomputing anything.
type State struct {
	SchemaVersion        string                  `json:"schema_version"`
	Scope                string                  `json:"scope"`
	Mode                 string                  `json:"mode"`
	StateVersion         int64                   `json:"state_version"`
	DerivedFromSeq       int64                   `json:"derived_from_seq"`
	StateHash            string                  `json:"state_hash"`
	ViewHash             string                  `json:"view_hash,omitempty"`
	CacheEpoch           int64                   `json:"cache_epoch"`
	InvalidationRequired bool                    `json:"invalidation_required"`
	ShadowValidated      bool                    `json:"shadow_validated"`
	AppliedToRuntime     bool                    `json:"applied_to_runtime"`
	Refs                 map[string]*RefState    `json:"refs"`
	Entities             map[string]*EntityState `json:"entities"`
	Gaps                 []GapRecord             `json:"gaps"`
}

// Transition is the deterministic projection of one event.
type Transition struct {
	Kind           string   `json:"kind"`
	Seq            int64    `json:"seq"`
	WallTs         int64    `json:"wall_ts"`
	Op             string   `json:"op"`
	Type           string   `json:"type,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	TraceID        string   `json:"trace_id,omitempty"`
	Doc            string   `json:"doc,omitempty"`
	Docs           []string `json:"docs,omitempty"`
	EntityID       string   `json:"entity_id,omitempty"`
	Actor          string   `json:"actor,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	ReasonCodes    []string `json:"reason_codes"`
	StateVersion   int64    `json:"state_version"`
	StateHash      string   `json:"state_hash"`
	DerivedFromSeq int64    `json:"derived_from_seq"`
	Verdict        string   `json:"verdict,omitempty"`
	RollbackTo     int64    `json:"rollback_to,omitempty"`
	Event          *Event   `json:"event,omitempty"`
}

// ScopeHistory retains every historical version for exact rollback.
//
// The full state of every version is NOT copied (that was O(N^2) in memory);
// instead each version keeps an incremental delta from its parent version and
// a historical state is materialized on demand (see materialize).
type ScopeHistory struct {
	State       State
	History     map[int64]State
	Transitions []Transition
	StaleSeqs   []int64
	MaxVersion  int64

	// nodes is the incremental version chain: version -> delta from parent.
	nodes map[int64]*scopeNode
	order []int64
	// staleDiverged marks that a stale binding already removed an event's
	// contribution from the replayed state (see checkRecordedHash).
	staleDiverged bool
}

// Projection is the deterministic fold of a complete event sequence.
type Projection struct {
	Scopes map[string]*ScopeHistory
	Legacy []Transition
	Issues []ProjectionIssue
	// lastSeq 是已应用的最大 seq（增量 ApplyRecord 的单调性约束）。
	lastSeq int64
}

type ProjectionIssue struct {
	Scope   string `json:"scope,omitempty"`
	Seq     int64  `json:"seq"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TimelineItem is the audit replay shape. A scoped feedback emits a feedback
// item followed by its derived state_transition item.
type TimelineItem struct {
	Kind         string   `json:"kind"`
	Seq          int64    `json:"seq"`
	WallTs       int64    `json:"wall_ts"`
	Op           string   `json:"op"`
	Type         string   `json:"type,omitempty"`
	Scope        string   `json:"scope,omitempty"`
	TraceID      string   `json:"trace_id,omitempty"`
	Doc          string   `json:"doc,omitempty"`
	Docs         []string `json:"docs,omitempty"`
	EntityID     string   `json:"entity_id,omitempty"`
	Actor        string   `json:"actor,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	ReasonCodes  []string `json:"reason_codes"`
	StateVersion int64    `json:"state_version,omitempty"`
	StateHash    string   `json:"state_hash,omitempty"`
	Verdict      string   `json:"verdict,omitempty"`
	RollbackTo   int64    `json:"rollback_to,omitempty"`
	Event        *Event   `json:"event,omitempty"`
}

type ReplayFilter struct {
	TraceID                 string
	Doc                     string
	EntityID                string
	Scope                   string
	ExpectedStateHash       string
	ExpectedStateVersion    int64
	HasExpectedStateVersion bool
	// AllowScope is an optional pure visibility predicate. A nil predicate
	// allows all scopes; storage adapters supply the Claims predicate.
	AllowScope func(string) bool
}

type ReplayReport struct {
	ChainVerified bool                    `json:"chain_verified"`
	Items         []TimelineItem          `json:"items"`
	States        map[string]StateSummary `json:"states"`
	// FailClosed is true when the replay found at least one mismatch: the
	// re-projection could not reproduce the request-time state, so the report
	// must not be treated as a valid audit.
	FailClosed bool `json:"fail_closed"`
	// Mismatches lists every detected discrepancy (empty when consistent).
	Mismatches []ReplayMismatch `json:"mismatches"`
}

// ReplayMismatch records one fail-closed discrepancy found during replay.
type ReplayMismatch struct {
	Scope   string `json:"scope,omitempty"`
	Seq     int64  `json:"seq,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type StateSummary struct {
	StateVersion   int64  `json:"state_version"`
	DerivedFromSeq int64  `json:"derived_from_seq"`
	StateHash      string `json:"state_hash"`
}

// StateHash hashes canonical state JSON. encoding/json sorts map keys, and all
// slices are constructed in deterministic order by the projector.
//
// StateHash and ViewHash are excluded from the digest: the hash describes the
// state content, not the hash fields themselves.
func StateHash(state State) string {
	state.StateHash = ""
	state.ViewHash = ""
	data, err := json.Marshal(state)
	if err != nil {
		// State contains only JSON-safe concrete types; keep the helper total.
		panic("feedback: canonical state marshal: " + err.Error())
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// CanonicalJSON is exposed for deterministic audit/report writers.
func CanonicalJSON(v any) ([]byte, error) { return json.Marshal(v) }

// EventDocs returns the sorted distinct document paths referenced by an event.
func EventDocs(event Event) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(event.TargetRefs))
	for _, ref := range event.TargetRefs {
		doc := ref.Doc
		if doc == "" {
			doc = ref.Ref
			if i := strings.IndexByte(doc, '#'); i >= 0 {
				doc = doc[:i]
			}
		}
		if doc != "" && !seen[doc] {
			seen[doc] = true
			out = append(out, doc)
		}
	}
	sort.Strings(out)
	return out
}

// EntityKey is the stable entity/fact aggregation key used by Project.
func EntityKey(event Event) string {
	if event.EntityID != "" {
		return event.EntityID
	}
	return event.FactKey
}

func clampReputation(v int) int {
	if v < -500 {
		return -500
	}
	if v > 500 {
		return 500
	}
	return v
}

func addUniqueSorted(values []string, value string) []string {
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	out := append(append([]string(nil), values...), value)
	sort.Strings(out)
	return out
}
