package feedback

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/events"
)

const (
	// ScenarioSchemaVersion identifies the feedback scenario JSONL contract.
	ScenarioSchemaVersion = "fb-bench-v1"
	// ScenarioReportSchemaVersion identifies the deterministic runner report.
	ScenarioReportSchemaVersion = "fb-bench-report-v1"

	ScenarioActionFeedback    = "feedback"
	ScenarioActionRegression  = "regression"
	ScenarioActionRollback    = "rollback"
	ScenarioActionEntryUpdate = "entry_update"

	ScenarioErrorInvalidEvent          = "INVALID_EVENT"
	ScenarioErrorCrossScope            = "CROSS_SCOPE"
	ScenarioErrorVersionMismatch       = "VERSION_MISMATCH"
	ScenarioErrorStateVersionMismatch  = "STATE_VERSION_MISMATCH"
	ScenarioErrorIdempotencyConflict   = "IDEMPOTENCY_CONFLICT"
	ScenarioErrorRollbackTargetMissing = "ROLLBACK_TARGET_NOT_FOUND"
	ScenarioErrorProjection            = "PROJECTION_ERROR"
	// ScenarioErrorTargetNotFound marks a target that does not exist (a
	// non-gap feedback may not reference a missing entry).
	ScenarioErrorTargetNotFound = "TARGET_NOT_FOUND"

	// ScenarioCorruptChainHash rewrites the hash of the appended record.
	ScenarioCorruptChainHash = "chain_hash"
	// ScenarioCorruptChainPrevHash rewrites the prev_hash of the appended record.
	ScenarioCorruptChainPrevHash = "chain_prev_hash"
	// ScenarioCorruptRecordedStateHash rewrites the state hash recorded in the
	// appended event.
	ScenarioCorruptRecordedStateHash = "recorded_state_hash"
	// ScenarioCorruptProjectionEvent mutates the appended event so the
	// deterministic projector rejects it.
	ScenarioCorruptProjectionEvent = "projection_event"
	// ScenarioCorruptProjectionType is the invalid feedback type used by the
	// projection_event corruption.
	ScenarioCorruptProjectionType = "corrupted_feedback_type"
)

// ScenarioEntry is a runtime-entry snapshot expressed in the JSONL contract.
// It is deliberately separate from EntrySnapshot so the existing public Go
// shape and its encoding remain unchanged.
type ScenarioEntry struct {
	EntryID      string `json:"entry_id"`
	ContentHash  string `json:"content_hash"`
	EntryVersion int    `json:"entry_version"`
	Scope        string `json:"scope"`
	ProjectID    string `json:"project_id,omitempty"`
	Ref          string `json:"ref"`
	Doc          string `json:"doc,omitempty"`
	Status       string `json:"status"`
}

func (e ScenarioEntry) snapshot() EntrySnapshot {
	return EntrySnapshot{
		EntryID: e.EntryID, ContentHash: e.ContentHash, EntryVersion: e.EntryVersion,
		Scope: e.Scope, ProjectID: e.ProjectID, Ref: e.Ref, Doc: e.Doc, Status: e.Status,
	}
}

// ScenarioStep is one deterministic runtime-observable operation. Event steps
// append canonical feedback/regression/rollback events; entry_update changes
// the current binding without appending a feedback event, modelling an entry
// edit or re-ingest between requests.
//
// Corrupt injects a deterministic corruption into the appended record so the
// audit / fail-closed paths (chain tampering, recorded state hash mismatch,
// projector rejection) become reachable in the benchmark.
type ScenarioStep struct {
	ID      string              `json:"id"`
	Action  string              `json:"action"`
	Event   *Event              `json:"event,omitempty"`
	Entry   *ScenarioEntry      `json:"entry,omitempty"`
	Corrupt *ScenarioCorruption `json:"corrupt,omitempty"`
	Expect  *StepExpectation    `json:"expect"`
}

// ScenarioCorruption injects a deterministic corruption into the record the
// step appends. It never touches the runtime state directly: the corrupted
// record is folded by the same deterministic projector as every other record.
type ScenarioCorruption struct {
	// Kind selects the corruption:
	//
	//	chain_hash          - the record hash is rewritten (chain verification fails)
	//	chain_prev_hash     - the record prev_hash is rewritten (chain verification fails)
	//	recorded_state_hash - the state hash recorded in the event is rewritten
	//	projection_event    - the recorded event is mutated so the projector rejects it
	Kind string `json:"kind"`
	// Value is the replacement value (optional; a deterministic placeholder is
	// used when it is empty).
	Value string `json:"value,omitempty"`
}

// StepExpectation contains only deterministic quantities. State hashes are
// always recomputed by the runner and checked through replay/rollback rather
// than copied from implementation output into the fixture.
type StepExpectation struct {
	ErrorCode     string   `json:"error_code,omitempty"`
	ErrorContains string   `json:"error_contains,omitempty"`
	Appended      bool     `json:"appended"`
	Applied       bool     `json:"applied"`
	Idempotent    bool     `json:"idempotent"`
	Seq           int64    `json:"seq"`
	StateVersion  int64    `json:"state_version"`
	ReasonCodes   []string `json:"reason_codes"`
	Verdict       string   `json:"verdict,omitempty"`
	StaleBinding  bool     `json:"stale_binding"`
	StaleSeqs     []int64  `json:"stale_seqs"`
}

// ExpectedRef is the exact would-be ref state expected after a scenario.
type ExpectedRef struct {
	EntryID         string               `json:"entry_id"`
	ContentHash     string               `json:"content_hash"`
	EntryVersion    int                  `json:"entry_version"`
	Reputation      int                  `json:"reputation"`
	FeedbackCount   int                  `json:"feedback_count"`
	Review          string               `json:"review"`
	WouldBeLiveness string               `json:"would_be_liveness"`
	ExpectedActions []string             `json:"expected_actions"`
	Corrections     []ExpectedCorrection `json:"corrections"`
	LastSeq         int64                `json:"last_seq"`
}

// ExpectedEntity is the exact would-be entity/fact aggregate.
type ExpectedEntity struct {
	Reputation      int                  `json:"reputation"`
	FeedbackCount   int                  `json:"feedback_count"`
	Review          string               `json:"review"`
	WouldBeLiveness string               `json:"would_be_liveness"`
	ExpectedActions []string             `json:"expected_actions"`
	Corrections     []ExpectedCorrection `json:"corrections"`
	LastSeq         int64                `json:"last_seq"`
}

type ExpectedCorrection struct {
	Kind    string   `json:"kind"`
	Content string   `json:"content"`
	Refs    []string `json:"refs"`
	Seq     int64    `json:"seq"`
}

type ExpectedGap struct {
	Refs     []string `json:"refs"`
	EntityID string   `json:"entity_id,omitempty"`
	FactKey  string   `json:"fact_key,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	TraceID  string   `json:"trace_id,omitempty"`
	Doc      string   `json:"doc,omitempty"`
	Seq      int64    `json:"seq"`
}

// ExpectedState is a complete, compact assertion over one scoped state.
type ExpectedState struct {
	StateVersion         int64                     `json:"state_version"`
	DerivedFromSeq       int64                     `json:"derived_from_seq"`
	CacheEpoch           int64                     `json:"cache_epoch"`
	InvalidationRequired bool                      `json:"invalidation_required"`
	ShadowValidated      bool                      `json:"shadow_validated"`
	AppliedToRuntime     bool                      `json:"applied_to_runtime"`
	StaleBinding         bool                      `json:"stale_binding"`
	RefCount             int                       `json:"ref_count"`
	EntityCount          int                       `json:"entity_count"`
	GapCount             int                       `json:"gap_count"`
	Refs                 map[string]ExpectedRef    `json:"refs"`
	Entities             map[string]ExpectedEntity `json:"entities"`
	Gaps                 []ExpectedGap             `json:"gaps"`
}

type ReplayFilterSpec struct {
	Scope    string `json:"scope,omitempty"`
	TraceID  string `json:"trace_id,omitempty"`
	Doc      string `json:"doc,omitempty"`
	EntityID string `json:"entity_id,omitempty"`
}

// ExpectedReplayItem asserts the stable audit fields of one timeline item.
type ExpectedReplayItem struct {
	Seq          int64    `json:"seq"`
	Kind         string   `json:"kind"`
	Scope        string   `json:"scope"`
	Docs         []string `json:"docs"`
	ReasonCodes  []string `json:"reason_codes"`
	StateVersion int64    `json:"state_version"`
	Verdict      string   `json:"verdict,omitempty"`
	RollbackTo   int64    `json:"rollback_to,omitempty"`
}

type ExpectedReplayState struct {
	StateVersion   int64 `json:"state_version"`
	DerivedFromSeq int64 `json:"derived_from_seq"`
}

// ReplayExpectation describes one full or filtered replay check.
type ReplayExpectation struct {
	Name               string                         `json:"name"`
	Filter             ReplayFilterSpec               `json:"filter"`
	RestrictVisibility bool                           `json:"restrict_visibility,omitempty"`
	VisibleScopes      []string                       `json:"visible_scopes,omitempty"`
	ChainVerified      bool                           `json:"chain_verified"`
	FailClosed         bool                           `json:"fail_closed"`
	ItemCount          int                            `json:"item_count"`
	Items              []ExpectedReplayItem           `json:"items"`
	States             map[string]ExpectedReplayState `json:"states"`
	MatchProjection    bool                           `json:"match_projection"`
}

// RollbackExpectation declares the rollback assertion of a scenario.
//
// The expected target hash is deliberately NOT part of the fixture: the runner
// captures it BEFORE the rollback is folded (see
// scenarioRuntime.rollbackTargets), so the assertion can never be
// self-confirming. The fixture only declares WHICH version must be restored
// and that the restore must succeed.
type RollbackExpectation struct {
	Scope       string `json:"scope"`
	ToVersion   int64  `json:"to_version"`
	HashMatches bool   `json:"hash_matches"`
	// StateVersion is the expected state version AFTER the rollback. It is
	// compared with the version captured before the rollback (and with the
	// projected state), so a rollback that restores the hash but not the
	// version fails the scenario.
	StateVersion int64 `json:"state_version,omitempty"`
}

// ExpectedProjectionIssue declares one projection issue the scenario expects
// (for example the STATE_HASH_MISMATCH of a tampered record). The comparison
// is exact on (code, seq, scope): a declared issue must be observed, and any
// observed issue that is not declared fails the scenario.
type ExpectedProjectionIssue struct {
	Scope string `json:"scope,omitempty"`
	Seq   int64  `json:"seq"`
	Code  string `json:"code"`
}

type ExpectedFinal struct {
	States   map[string]ExpectedState `json:"states"`
	Replays  []ReplayExpectation      `json:"replays"`
	Rollback *RollbackExpectation     `json:"rollback,omitempty"`
	// ProjectionIssues declares the projection issues the scenario expects
	// (a tampered chain must disclose them, not hide them).
	ProjectionIssues []ExpectedProjectionIssue `json:"projection_issues,omitempty"`
}

// Scenario is one JSONL row. Synthetic and AppliedToRuntime are mandatory
// boundary declarations: the fixture never contains question truth and never
// claims to mutate runtime retrieval or entries.
type Scenario struct {
	SchemaVersion    string          `json:"schema_version"`
	ID               string          `json:"id"`
	Category         string          `json:"category"`
	Description      string          `json:"description"`
	Synthetic        bool            `json:"synthetic"`
	AppliedToRuntime bool            `json:"applied_to_runtime"`
	SeedEntries      []ScenarioEntry `json:"seed_entries"`
	Steps            []ScenarioStep  `json:"steps"`
	ExpectFinal      *ExpectedFinal  `json:"expect_final"`
}

// StepResult is the observed result of one scenario operation.
type StepResult struct {
	ID           string   `json:"id"`
	Action       string   `json:"action"`
	Pass         bool     `json:"pass"`
	ErrorCode    string   `json:"error_code,omitempty"`
	Error        string   `json:"error,omitempty"`
	Appended     bool     `json:"appended"`
	Applied      bool     `json:"applied"`
	Idempotent   bool     `json:"idempotent"`
	Seq          int64    `json:"seq"`
	StateVersion int64    `json:"state_version"`
	StateHash    string   `json:"state_hash,omitempty"`
	ReasonCodes  []string `json:"reason_codes"`
	Verdict      string   `json:"verdict,omitempty"`
	StaleBinding bool     `json:"stale_binding"`
	StaleSeqs    []int64  `json:"stale_seqs"`
}

type ScenarioReplayResult struct {
	Name       string       `json:"name"`
	Report     ReplayReport `json:"report"`
	Consistent bool         `json:"consistent"`
	Reasons    []string     `json:"reasons"`
}

// RollbackResult is the observed result of one rollback assertion.
//
// Every dimension is compared against the snapshot captured BEFORE the
// rollback was folded: the state version, the state hash and the refs/entities
// snapshot. A rollback that only restores the hash (or only the version) is
// disclosed instead of passing.
type RollbackResult struct {
	Scope      string `json:"scope"`
	ToVersion  int64  `json:"to_version"`
	TargetHash string `json:"target_hash"`
	ActualHash string `json:"actual_hash"`
	// TargetSaved reports whether the target snapshot was captured before the
	// rollback was folded (the only trustworthy source for the assertion).
	TargetSaved bool `json:"target_saved"`
	HashMatches bool `json:"hash_matches"`
	// TargetStateVersion / ActualStateVersion are the state versions of the
	// captured target snapshot and of the state after the rollback.
	TargetStateVersion  int64 `json:"target_state_version"`
	ActualStateVersion  int64 `json:"actual_state_version"`
	StateVersionMatches bool  `json:"state_version_matches"`
	// RefsMatch / EntitiesMatch compare the refs/entities snapshot captured
	// before the rollback with the state after the rollback.
	RefsMatch         bool     `json:"refs_match"`
	EntitiesMatch     bool     `json:"entities_match"`
	TargetRefCount    int      `json:"target_ref_count"`
	ActualRefCount    int      `json:"actual_ref_count"`
	TargetEntityCount int      `json:"target_entity_count"`
	ActualEntityCount int      `json:"actual_entity_count"`
	RefDiffs          []string `json:"ref_diffs,omitempty"`
	EntityDiffs       []string `json:"entity_diffs,omitempty"`
}

// ScenarioResult includes the full runtime-observable shadow states and replay
// reports so a failure can be diagnosed without reading question truth.
type ScenarioResult struct {
	ID               string                 `json:"id"`
	Category         string                 `json:"category"`
	Description      string                 `json:"description"`
	Pass             bool                   `json:"pass"`
	Reason           string                 `json:"reason"`
	Reasons          []string               `json:"reasons"`
	Steps            []StepResult           `json:"steps"`
	States           map[string]State       `json:"states"`
	Replays          []ScenarioReplayResult `json:"replays"`
	Rollback         *RollbackResult        `json:"rollback,omitempty"`
	ProjectionIssues []ProjectionIssue      `json:"projection_issues"`
	AppliedToRuntime bool                   `json:"applied_to_runtime"`
}

// BenchmarkReport is deterministic except for GeneratedAt, which the CLI sets
// once per invocation. RunScenarios itself never reads a clock.
type BenchmarkReport struct {
	SchemaVersion    string           `json:"schema_version"`
	GeneratedAt      string           `json:"generated_at,omitempty"`
	ScenarioCount    int              `json:"scenario_count"`
	Passed           int              `json:"passed"`
	Failed           int              `json:"failed"`
	Synthetic        bool             `json:"synthetic"`
	AppliedToRuntime bool             `json:"applied_to_runtime"`
	Scenarios        []ScenarioResult `json:"scenarios"`
}

// LoadScenariosJSONL strictly decodes fb-bench-v1 rows. Unknown fields,
// duplicate ids, missing mandatory sections, and trailing JSON are rejected.
func LoadScenariosJSONL(path string) ([]Scenario, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	scenarios := make([]Scenario, 0)
	seen := map[string]bool{}
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.DisallowUnknownFields()
		var scenario Scenario
		if err := decoder.Decode(&scenario); err != nil {
			return nil, fmt.Errorf("feedback scenarios: line %d: %w", lineNo, err)
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			if err == nil {
				return nil, fmt.Errorf("feedback scenarios: line %d: trailing JSON value", lineNo)
			}
			return nil, fmt.Errorf("feedback scenarios: line %d: trailing data: %w", lineNo, err)
		}
		if err := ValidateScenario(&scenario); err != nil {
			return nil, fmt.Errorf("feedback scenarios: line %d: %w", lineNo, err)
		}
		if seen[scenario.ID] {
			return nil, fmt.Errorf("feedback scenarios: line %d: duplicate scenario id %q", lineNo, scenario.ID)
		}
		seen[scenario.ID] = true
		scenarios = append(scenarios, scenario)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("feedback scenarios: scan: %w", err)
	}
	if len(scenarios) == 0 {
		return nil, fmt.Errorf("feedback scenarios: no scenarios in %s", path)
	}
	return scenarios, nil
}

// ValidateScenario checks the JSONL envelope without rejecting intentionally
// invalid feedback events used by negative scenarios.
func ValidateScenario(scenario *Scenario) error {
	if scenario == nil {
		return fmt.Errorf("feedback scenario: nil scenario")
	}
	if scenario.SchemaVersion != ScenarioSchemaVersion {
		return fmt.Errorf("feedback scenario %q: schema_version must be %s", scenario.ID, ScenarioSchemaVersion)
	}
	if strings.TrimSpace(scenario.ID) == "" {
		return fmt.Errorf("feedback scenario: id required")
	}
	if strings.TrimSpace(scenario.Category) == "" {
		return fmt.Errorf("feedback scenario %q: category required", scenario.ID)
	}
	if strings.TrimSpace(scenario.Description) == "" {
		return fmt.Errorf("feedback scenario %q: description required", scenario.ID)
	}
	if !scenario.Synthetic {
		return fmt.Errorf("feedback scenario %q: synthetic must be true", scenario.ID)
	}
	if scenario.AppliedToRuntime {
		return fmt.Errorf("feedback scenario %q: applied_to_runtime must be false", scenario.ID)
	}
	if scenario.SeedEntries == nil {
		return fmt.Errorf("feedback scenario %q: seed_entries required (use [] for none)", scenario.ID)
	}
	for i := range scenario.SeedEntries {
		if err := validateScenarioEntry(scenario.SeedEntries[i]); err != nil {
			return fmt.Errorf("feedback scenario %q: seed_entries[%d]: %w", scenario.ID, i, err)
		}
	}
	if len(scenario.Steps) == 0 {
		return fmt.Errorf("feedback scenario %q: steps required", scenario.ID)
	}
	stepIDs := map[string]bool{}
	for i := range scenario.Steps {
		step := &scenario.Steps[i]
		if strings.TrimSpace(step.ID) == "" {
			return fmt.Errorf("feedback scenario %q: steps[%d].id required", scenario.ID, i)
		}
		if stepIDs[step.ID] {
			return fmt.Errorf("feedback scenario %q: duplicate step id %q", scenario.ID, step.ID)
		}
		stepIDs[step.ID] = true
		if step.Expect == nil {
			return fmt.Errorf("feedback scenario %q: step %q: expect required", scenario.ID, step.ID)
		}
		if step.Expect.ErrorCode != "" && !validScenarioErrorCode(step.Expect.ErrorCode) {
			return fmt.Errorf("feedback scenario %q: step %q: unknown error_code %q", scenario.ID, step.ID, step.Expect.ErrorCode)
		}
		switch step.Action {
		case ScenarioActionFeedback, ScenarioActionRegression, ScenarioActionRollback:
			if step.Event == nil {
				return fmt.Errorf("feedback scenario %q: step %q: event required", scenario.ID, step.ID)
			}
			if step.Entry != nil {
				return fmt.Errorf("feedback scenario %q: step %q: entry is only valid for entry_update", scenario.ID, step.ID)
			}
			if err := validateScenarioEventEnvelope(*step.Event); err != nil {
				return fmt.Errorf("feedback scenario %q: step %q: %w", scenario.ID, step.ID, err)
			}
			wantOp := map[string]string{
				ScenarioActionFeedback: OpFeedback, ScenarioActionRegression: OpFeedbackRegression, ScenarioActionRollback: OpFeedbackRollback,
			}[step.Action]
			if step.Event.Op != wantOp {
				return fmt.Errorf("feedback scenario %q: step %q: action %s requires op %s", scenario.ID, step.ID, step.Action, wantOp)
			}
			if step.Corrupt != nil {
				if err := validateScenarioCorruption(step.Corrupt); err != nil {
					return fmt.Errorf("feedback scenario %q: step %q: %w", scenario.ID, step.ID, err)
				}
			}
		case ScenarioActionEntryUpdate:
			if step.Entry == nil {
				return fmt.Errorf("feedback scenario %q: step %q: entry required", scenario.ID, step.ID)
			}
			if step.Event != nil {
				return fmt.Errorf("feedback scenario %q: step %q: event is not valid for entry_update", scenario.ID, step.ID)
			}
			if step.Corrupt != nil {
				return fmt.Errorf("feedback scenario %q: step %q: corrupt is not valid for entry_update", scenario.ID, step.ID)
			}
			if err := validateScenarioEntry(*step.Entry); err != nil {
				return fmt.Errorf("feedback scenario %q: step %q: %w", scenario.ID, step.ID, err)
			}
		default:
			return fmt.Errorf("feedback scenario %q: step %q: unsupported action %q", scenario.ID, step.ID, step.Action)
		}
	}
	if scenario.ExpectFinal == nil {
		return fmt.Errorf("feedback scenario %q: expect_final required", scenario.ID)
	}
	if scenario.ExpectFinal.States == nil {
		return fmt.Errorf("feedback scenario %q: expect_final.states required (use {} for none)", scenario.ID)
	}
	if len(scenario.ExpectFinal.Replays) == 0 {
		return fmt.Errorf("feedback scenario %q: expect_final.replays required", scenario.ID)
	}
	for scope, expected := range scenario.ExpectFinal.States {
		if expected.AppliedToRuntime {
			return fmt.Errorf("feedback scenario %q: expected state %s applied_to_runtime must be false", scenario.ID, scope)
		}
		if expected.Refs == nil || expected.Entities == nil || expected.Gaps == nil {
			return fmt.Errorf("feedback scenario %q: expected state %s requires refs/entities/gaps collections", scenario.ID, scope)
		}
	}
	replayNames := map[string]bool{}
	for i := range scenario.ExpectFinal.Replays {
		replay := &scenario.ExpectFinal.Replays[i]
		if strings.TrimSpace(replay.Name) == "" {
			return fmt.Errorf("feedback scenario %q: replay[%d].name required", scenario.ID, i)
		}
		if replayNames[replay.Name] {
			return fmt.Errorf("feedback scenario %q: duplicate replay name %q", scenario.ID, replay.Name)
		}
		replayNames[replay.Name] = true
		if replay.Items == nil || replay.States == nil {
			return fmt.Errorf("feedback scenario %q: replay %s requires items/states collections", scenario.ID, replay.Name)
		}
	}
	if scenario.ExpectFinal.Rollback != nil {
		if scenario.ExpectFinal.Rollback.ToVersion < 0 {
			return fmt.Errorf("feedback scenario %q: rollback.to_version must be non-negative", scenario.ID)
		}
		if scenario.ExpectFinal.Rollback.StateVersion < 0 {
			return fmt.Errorf("feedback scenario %q: rollback.state_version must be non-negative", scenario.ID)
		}
		if strings.TrimSpace(scenario.ExpectFinal.Rollback.Scope) == "" {
			return fmt.Errorf("feedback scenario %q: rollback.scope required", scenario.ID)
		}
	}
	for i, issue := range scenario.ExpectFinal.ProjectionIssues {
		if strings.TrimSpace(issue.Code) == "" {
			return fmt.Errorf("feedback scenario %q: projection_issues[%d].code required", scenario.ID, i)
		}
	}
	return nil
}

// validateScenarioCorruption checks the corruption kind of a step.
func validateScenarioCorruption(corrupt *ScenarioCorruption) error {
	switch corrupt.Kind {
	case ScenarioCorruptChainHash, ScenarioCorruptChainPrevHash,
		ScenarioCorruptRecordedStateHash, ScenarioCorruptProjectionEvent:
		return nil
	default:
		return fmt.Errorf("unsupported corruption kind %q", corrupt.Kind)
	}
}

func validScenarioErrorCode(code string) bool {
	switch code {
	case ScenarioErrorInvalidEvent, ScenarioErrorCrossScope, ScenarioErrorVersionMismatch,
		ScenarioErrorStateVersionMismatch, ScenarioErrorIdempotencyConflict,
		ScenarioErrorRollbackTargetMissing, ScenarioErrorProjection, ScenarioErrorTargetNotFound:
		return true
	default:
		return false
	}
}

func validateScenarioEventEnvelope(event Event) error {
	if event.SchemaVersion != SchemaVersion {
		return fmt.Errorf("event schema_version must be %s", SchemaVersion)
	}
	if strings.TrimSpace(event.Actor) == "" {
		return fmt.Errorf("event actor required")
	}
	return nil
}

func validateScenarioEntry(entry ScenarioEntry) error {
	if strings.TrimSpace(entry.EntryID) == "" {
		return fmt.Errorf("entry_id required")
	}
	if strings.TrimSpace(entry.ContentHash) == "" {
		return fmt.Errorf("content_hash required")
	}
	if entry.EntryVersion <= 0 {
		return fmt.Errorf("entry_version must be positive")
	}
	if err := ValidateScope(entry.Scope); err != nil {
		return err
	}
	if strings.TrimSpace(entry.Ref) == "" {
		return fmt.Errorf("ref required")
	}
	switch entry.Status {
	case EntryStatusActive, EntryStatusPending, EntryStatusHistorical, EntryStatusDeprecated:
	default:
		return fmt.Errorf("invalid entry status %q", entry.Status)
	}
	wantProject := ScopeProjectID(entry.Scope)
	if entry.ProjectID != wantProject {
		return fmt.Errorf("project_id %q does not match scope %s", entry.ProjectID, entry.Scope)
	}
	return nil
}

// RunScenarios executes the pure benchmark. It never reads a database, calls a
// network service, reads question truth, or mutates retrieval entries.
func RunScenarios(scenarios []Scenario) BenchmarkReport {
	report := BenchmarkReport{
		SchemaVersion: ScenarioReportSchemaVersion, ScenarioCount: len(scenarios),
		Synthetic: true, AppliedToRuntime: false, Scenarios: make([]ScenarioResult, 0, len(scenarios)),
	}
	for i := range scenarios {
		result := runScenario(&scenarios[i])
		report.Scenarios = append(report.Scenarios, result)
		if result.Pass {
			report.Passed++
		} else {
			report.Failed++
		}
	}
	return report
}

func runScenario(scenario *Scenario) ScenarioResult {
	result := ScenarioResult{
		ID: scenario.ID, Category: scenario.Category, Description: scenario.Description,
		Reasons: []string{}, Steps: []StepResult{}, States: map[string]State{}, Replays: []ScenarioReplayResult{},
		ProjectionIssues: []ProjectionIssue{}, AppliedToRuntime: false,
	}
	fail := func(format string, args ...any) {
		result.Reasons = append(result.Reasons, fmt.Sprintf(format, args...))
	}
	if err := ValidateScenario(scenario); err != nil {
		fail("scenario invalid: %v", err)
		result.Pass = false
		result.Reason = strings.Join(result.Reasons, "; ")
		return result
	}

	runtime, err := newScenarioRuntime(scenario.SeedEntries)
	if err != nil {
		fail("initialize runtime: %v", err)
		result.Pass = false
		result.Reason = strings.Join(result.Reasons, "; ")
		return result
	}
	for i := range scenario.Steps {
		step := &scenario.Steps[i]
		var observed StepResult
		switch step.Action {
		case ScenarioActionEntryUpdate:
			observed = runtime.updateEntry(*step.Entry)
		default:
			observed = runtime.appendEvent(*step.Event, step.Corrupt)
		}
		observed.ID = step.ID
		observed.Action = step.Action
		reasons := compareStepExpectation(*step.Expect, observed)
		observed.Pass = len(reasons) == 0
		for _, reason := range reasons {
			fail("step %s: %s", step.ID, reason)
		}
		result.Steps = append(result.Steps, observed)
	}

	scopes := make([]string, 0, len(runtime.projection.Scopes))
	for scope := range runtime.projection.Scopes {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		state, _ := runtime.projection.StateFor(scope)
		result.States[scope] = state
		if state.AppliedToRuntime {
			fail("state %s: applied_to_runtime must be false", scope)
		}
	}
	compareProjectionIssues(scenario.ExpectFinal.ProjectionIssues, runtime.projection.Issues, fail, &result)

	expectedScopes := make([]string, 0, len(scenario.ExpectFinal.States))
	for scope := range scenario.ExpectFinal.States {
		expectedScopes = append(expectedScopes, scope)
	}
	sort.Strings(expectedScopes)
	// The declared scopes must match the projected scopes EXACTLY: an extra
	// scope in the projection is an undeclared state and fails the scenario.
	if !slices.Equal(expectedScopes, scopes) {
		fail("final state scopes: expected %v got %v", expectedScopes, scopes)
	}
	for _, scope := range expectedScopes {
		expected := scenario.ExpectFinal.States[scope]
		actual, ok := runtime.projection.StateFor(scope)
		if !ok {
			actual = EmptyState(scope)
		}
		for _, reason := range compareExpectedState(scope, expected, actual, runtime.projection.HasStaleBinding(scope)) {
			fail("final state %s: %s", scope, reason)
		}
	}

	for i := range scenario.ExpectFinal.Replays {
		expected := scenario.ExpectFinal.Replays[i]
		replayResult := runtime.checkReplay(expected)
		result.Replays = append(result.Replays, replayResult)
		if !replayResult.Consistent {
			for _, reason := range replayResult.Reasons {
				fail("replay %s: %s", expected.Name, reason)
			}
		}
	}

	if expected := scenario.ExpectFinal.Rollback; expected != nil {
		rollback, reasons := verifyRollback(*expected, runtime)
		result.Rollback = &rollback
		for _, reason := range reasons {
			fail("rollback scope=%s to_version=%d: %s", expected.Scope, expected.ToVersion, reason)
		}
	}

	result.Pass = len(result.Reasons) == 0
	if result.Pass {
		result.Reason = "all expectations matched"
	} else {
		result.Reason = strings.Join(result.Reasons, "; ")
	}
	return result
}

type scenarioStepError struct {
	code    string
	message string
}

func (e *scenarioStepError) Error() string { return e.message }

func scenarioError(code, format string, args ...any) *scenarioStepError {
	return &scenarioStepError{code: code, message: fmt.Sprintf(format, args...)}
}

type scenarioIdempotencyEntry struct {
	event Event
	seq   int64
}

type scenarioRuntime struct {
	entries     []ScenarioEntry
	candidates  []EntryCandidate
	bindings    map[string]Binding
	records     []Record
	projection  *Projection
	idempotency map[string]scenarioIdempotencyEntry
	// rollbackTargets 保存「回滚发生前」的目标版本快照：回滚断言必须使用
	// 回滚前独立保存的快照，不能由同一次 fold 事后推导（否则断言自证）。
	rollbackTargets map[string]rollbackTargetSnapshot
}

// rollbackTargetSnapshot is the pre-rollback snapshot of a rollback target.
//
// It is captured BEFORE the rollback event is folded: the post-rollback state
// is compared against this snapshot (state version, state hash, refs and
// entities), never against a value derived from the same fold — a broken fold
// would otherwise compare equal to itself.
type rollbackTargetSnapshot struct {
	StateVersion int64
	StateHash    string
	Refs         map[string]*RefState
	Entities     map[string]*EntityState
}

// newRollbackTargetSnapshot copies the state of a rollback target.
func newRollbackTargetSnapshot(state State) rollbackTargetSnapshot {
	snapshot := rollbackTargetSnapshot{
		StateVersion: state.StateVersion,
		StateHash:    state.StateHash,
		Refs:         map[string]*RefState{},
		Entities:     map[string]*EntityState{},
	}
	for key, value := range state.Refs {
		snapshot.Refs[key] = cloneRefState(value)
	}
	for key, value := range state.Entities {
		snapshot.Entities[key] = cloneEntityState(value)
	}
	return snapshot
}

func newScenarioRuntime(seed []ScenarioEntry) (*scenarioRuntime, error) {
	entries := append([]ScenarioEntry(nil), seed...)
	bindings := scenarioBindings(entries)
	projection, err := Project(nil, bindings)
	if err != nil {
		return nil, err
	}
	return &scenarioRuntime{
		entries: entries, candidates: scenarioCandidates(entries), bindings: bindings,
		records: []Record{}, projection: projection,
		idempotency:     map[string]scenarioIdempotencyEntry{},
		rollbackTargets: map[string]rollbackTargetSnapshot{},
	}, nil
}

func scenarioBindings(entries []ScenarioEntry) map[string]Binding {
	snapshots := make([]EntrySnapshot, 0, len(entries))
	for _, entry := range entries {
		snapshots = append(snapshots, entry.snapshot())
	}
	return BuildBindings(snapshots)
}

// scenarioCandidates exposes the seed entries to the SHARED target resolver
// (production and benchmark resolve a target exactly the same way).
func scenarioCandidates(entries []ScenarioEntry) []EntryCandidate {
	snapshots := make([]EntrySnapshot, 0, len(entries))
	for _, entry := range entries {
		snapshots = append(snapshots, entry.snapshot())
	}
	return EntryCandidatesFromSnapshots(snapshots)
}

func (r *scenarioRuntime) updateEntry(entry ScenarioEntry) StepResult {
	result := emptyStepResult(ScenarioActionEntryUpdate)
	if err := validateScenarioEntry(entry); err != nil {
		result.ErrorCode = ScenarioErrorInvalidEvent
		result.Error = err.Error()
		return result
	}
	entries := append([]ScenarioEntry(nil), r.entries...)
	replaced := false
	for i := range entries {
		if entries[i].EntryID == entry.EntryID {
			entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		entries = append(entries, entry)
	}
	bindings := scenarioBindings(entries)
	projection, err := Project(r.records, bindings)
	if err != nil {
		result.ErrorCode = ScenarioErrorProjection
		result.Error = err.Error()
		return result
	}
	r.entries, r.bindings, r.projection = entries, bindings, projection
	r.candidates = scenarioCandidates(entries)
	if state, ok := projection.StateFor(entry.Scope); ok {
		result.StateVersion = state.StateVersion
		result.StateHash = state.StateHash
	}
	r.fillStale(&result, entry.Scope)
	return result
}

func (r *scenarioRuntime) appendEvent(input Event, corrupt *ScenarioCorruption) StepResult {
	action := input.Op
	result := emptyStepResult(action)
	event := *cloneEvent(input)
	clearScenarioRuntimeMetadata(&event)
	if err := validateScenarioEventEnvelope(event); err != nil {
		result.ErrorCode = ScenarioErrorInvalidEvent
		result.Error = err.Error()
		return result
	}

	switch event.Op {
	case OpFeedback:
		prepared, err := prepareScenarioFeedback(event, r.candidates)
		if err != nil {
			result.ErrorCode = err.code
			result.Error = err.message
			return result
		}
		event = prepared
	case OpFeedbackRegression, OpFeedbackRollback:
		scope, err := NormalizeScope(event.FeedbackScope)
		if err != nil {
			result.ErrorCode = ScenarioErrorInvalidEvent
			result.Error = err.Error()
			return result
		}
		event.FeedbackScope = scope
		if err := ValidateEvent(event); err != nil {
			result.ErrorCode = ScenarioErrorInvalidEvent
			result.Error = err.Error()
			return result
		}
	default:
		result.ErrorCode = ScenarioErrorInvalidEvent
		result.Error = fmt.Sprintf("unsupported op %q", event.Op)
		return result
	}

	key, err := IdempotencyKey(event)
	if err != nil {
		result.ErrorCode = ScenarioErrorInvalidEvent
		result.Error = err.Error()
		return result
	}
	event.IdempotencyKey = key
	idempotencyID := event.FeedbackScope + "\x00" + key
	if existing, ok := r.idempotency[idempotencyID]; ok {
		same, err := sameScenarioRequest(existing.event, event)
		if err != nil {
			result.ErrorCode = ScenarioErrorInvalidEvent
			result.Error = err.Error()
			return result
		}
		if !same {
			result.ErrorCode = ScenarioErrorIdempotencyConflict
			result.Error = "idempotency key reused with a different request"
			return result
		}
		result = stepResultFromEvent(existing.event, existing.seq)
		result.Appended = false
		result.Idempotent = true
		r.fillStale(&result, event.FeedbackScope)
		return result
	}

	currentVersion := scenarioStateVersion(r.projection, event.FeedbackScope)
	if (event.ExpectedStateVersionSet || event.ExpectedStateVersion > 0) && event.ExpectedStateVersion != currentVersion {
		result.ErrorCode = ScenarioErrorStateVersionMismatch
		result.Error = fmt.Sprintf("expected_state_version=%d current=%d", event.ExpectedStateVersion, currentVersion)
		return result
	}

	switch event.Op {
	case OpFeedbackRegression:
		gate := EvaluateGate(GateInput{
			Baseline: *event.Baseline, Candidate: *event.Candidate,
			CoreDiffCount: event.CoreDiffCount, StaleBinding: r.projection.HasStaleBinding(event.FeedbackScope),
		})
		event.Verdict = gate.Verdict
		event.ReasonCodes = append([]string(nil), gate.Reasons...)
		event.StaleBinding = gate.Reasons != nil && containsString(gate.Reasons, ReasonStaleBinding)
	case OpFeedbackRollback:
		// 回滚目标必须在回滚发生前就存在；同时把「回滚前」的目标快照独立保存
		// 下来：回滚断言必须使用这份快照，不能由同一次 fold 事后推导。
		if target, ok := r.projection.HistoryFor(event.FeedbackScope, event.RollbackTo); ok {
			r.rollbackTargets[rollbackTargetKey(event.FeedbackScope, event.RollbackTo)] = newRollbackTargetSnapshot(target)
		} else if event.RollbackTo != 0 {
			result.ErrorCode = ScenarioErrorRollbackTargetMissing
			result.Error = fmt.Sprintf("rollback target version %d not found", event.RollbackTo)
			return result
		}
	}

	// 投影级篡改：让确定性投影器拒绝这条事件（PROJECTION_ERROR 路径）。
	if corrupt != nil && corrupt.Kind == ScenarioCorruptProjectionEvent {
		event.Type = ScenarioCorruptProjectionType
	}

	seq := r.lastSeq() + 1
	prospective := Record{Seq: seq, WallTs: scenarioWallTs(event, seq), Actor: event.Actor, Event: event}
	records := append(append([]Record(nil), r.records...), prospective)
	projected, err := Project(records, r.bindings)
	if err != nil {
		result.ErrorCode = ScenarioErrorProjection
		result.Error = err.Error()
		return result
	}
	state, ok := projected.StateFor(event.FeedbackScope)
	if !ok {
		result.ErrorCode = ScenarioErrorProjection
		result.Error = "projected scope missing"
		return result
	}

	switch event.Op {
	case OpFeedback:
		stale := false
		if history := projected.Scopes[event.FeedbackScope]; history != nil {
			for _, staleSeq := range history.StaleSeqs {
				if staleSeq == seq {
					stale = true
					break
				}
			}
		}
		event.Applied = !stale
		event.ReasonCodes = []string{}
		if stale {
			event.ReasonCodes = []string{ReasonStaleBinding}
		}
	case OpFeedbackRegression:
		event.Applied = event.Verdict == VerdictPass
	case OpFeedbackRollback:
		event.Applied = true
		event.ReasonCodes = []string{}
	}
	event.StateVersion = state.StateVersion
	event.StateHash = state.StateHash
	event.DerivedFromSeq = state.DerivedFromSeq
	event.CacheEpoch = state.CacheEpoch
	event.InvalidationRequired = state.InvalidationRequired
	event.ShadowValidated = state.ShadowValidated

	// 记录哈希篡改：链上记录的 state_hash 与确定性重投影不一致 → 重放 fail-closed。
	if corrupt != nil && corrupt.Kind == ScenarioCorruptRecordedStateHash {
		event.StateHash = scenarioCorruptValue(corrupt, strings.Repeat("0", 64))
	}

	payload, err := json.Marshal(event)
	if err != nil {
		result.ErrorCode = ScenarioErrorProjection
		result.Error = err.Error()
		return result
	}
	prevHash := events.GenesisHash
	if len(r.records) > 0 {
		prevHash = r.records[len(r.records)-1].Hash
	}
	record := Record{
		Seq: seq, WallTs: prospective.WallTs, Actor: event.Actor, Payload: string(payload),
		PrevHash: prevHash, Hash: events.Hash(string(payload), prevHash), Event: event,
	}
	// 链级篡改：hash / prev_hash 被改写 → 链校验失败 → 重放 fail-closed。
	switch {
	case corrupt != nil && corrupt.Kind == ScenarioCorruptChainHash:
		record.Hash = scenarioCorruptValue(corrupt, strings.Repeat("f", 64))
	case corrupt != nil && corrupt.Kind == ScenarioCorruptChainPrevHash:
		record.PrevHash = scenarioCorruptValue(corrupt, strings.Repeat("e", 64))
	}
	records[len(records)-1] = record
	finalProjection, err := Project(records, r.bindings)
	if err != nil {
		result.ErrorCode = ScenarioErrorProjection
		result.Error = err.Error()
		return result
	}

	r.records = records
	r.projection = finalProjection
	r.idempotency[idempotencyID] = scenarioIdempotencyEntry{event: event, seq: seq}
	result = stepResultFromEvent(event, seq)
	result.Appended = true
	r.fillStale(&result, event.FeedbackScope)
	return result
}

func prepareScenarioFeedback(event Event, candidates []EntryCandidate) (Event, *scenarioStepError) {
	scope, err := NormalizeScope(event.FeedbackScope)
	if err != nil {
		return Event{}, scenarioError(ScenarioErrorInvalidEvent, "%v", err)
	}
	event.FeedbackScope = scope
	if err := ValidateEvent(event); err != nil {
		return Event{}, scenarioError(ScenarioErrorInvalidEvent, "%v", err)
	}

	targets := make([]TargetRef, 0, len(event.TargetRefs))
	for _, target := range event.TargetRefs {
		resolved, err := ResolveTarget(candidates, scope, TargetRequest{
			Ref: target.Ref, Doc: target.Doc, EntryID: target.EntryID,
			ContentHash: target.ContentHash, EntryVersion: target.EntryVersion,
			Scope: target.Scope, ProjectID: target.ProjectID, Type: event.Type,
			ExpectedEntryVersion:    event.ExpectedEntryVersion,
			ExpectedEntryVersionSet: event.ExpectedEntryVersionSet,
		})
		if err != nil {
			return Event{}, scenarioError(scenarioResolveErrorCode(err), "%v", err)
		}
		targets = append(targets, resolved)
	}
	event.TargetRefs = targets
	if err := ValidateEvent(event); err != nil {
		return Event{}, scenarioError(ScenarioErrorInvalidEvent, "%v", err)
	}
	return event, nil
}

// scenarioResolveErrorCode maps a shared resolver failure to the benchmark
// error codes (the same classification the production HTTP status uses).
func scenarioResolveErrorCode(err error) string {
	switch TargetResolveKindOf(err) {
	case TargetResolveForbidden:
		return ScenarioErrorCrossScope
	case TargetResolveConflict:
		return ScenarioErrorVersionMismatch
	case TargetResolveNotFound:
		return ScenarioErrorTargetNotFound
	default:
		return ScenarioErrorInvalidEvent
	}
}

func sameScenarioRequest(existing, requested Event) (bool, error) {
	if existing.Op != requested.Op {
		return false, nil
	}
	left, err := CanonicalIdempotencyKey(existing)
	if err != nil {
		return false, err
	}
	right, err := CanonicalIdempotencyKey(requested)
	if err != nil {
		return false, err
	}
	return left == right, nil
}

func clearScenarioRuntimeMetadata(event *Event) {
	event.StateVersion = 0
	event.StateHash = ""
	event.DerivedFromSeq = 0
	event.Applied = false
	event.ReasonCodes = nil
	event.CacheEpoch = 0
	event.InvalidationRequired = false
	event.ShadowValidated = false
	event.StaleBinding = false
	event.Verdict = ""
}

func emptyStepResult(action string) StepResult {
	return StepResult{ID: "", Action: action, ReasonCodes: []string{}, StaleSeqs: []int64{}}
}

func stepResultFromEvent(event Event, seq int64) StepResult {
	return StepResult{
		ID: "", Action: event.Op, Appended: false, Applied: event.Applied, Idempotent: false,
		Seq: seq, StateVersion: event.StateVersion, StateHash: event.StateHash,
		ReasonCodes: append([]string(nil), event.ReasonCodes...), Verdict: event.Verdict,
		StaleBinding: event.StaleBinding || containsString(event.ReasonCodes, ReasonStaleBinding),
		StaleSeqs:    []int64{},
	}
}

func (r *scenarioRuntime) fillStale(result *StepResult, scope string) {
	result.StaleBinding = r.projection.HasStaleBinding(scope)
	result.StaleSeqs = []int64{}
	if history := r.projection.Scopes[scope]; history != nil {
		result.StaleSeqs = append(result.StaleSeqs, history.StaleSeqs...)
	}
}

func (r *scenarioRuntime) lastSeq() int64 {
	if len(r.records) == 0 {
		return 0
	}
	return r.records[len(r.records)-1].Seq
}

func scenarioWallTs(event Event, seq int64) int64 {
	if event.Timestamp > 0 {
		return event.Timestamp
	}
	return seq * 1000
}

func scenarioStateVersion(projection *Projection, scope string) int64 {
	if state, ok := projection.StateFor(scope); ok {
		return state.StateVersion
	}
	return 0
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// compareProjectionIssues compares the observed projection issues with the
// declared ones.
//
// The comparison is EXACT on (code, seq, scope):
//
//   - a declared issue must be observed (same code, same seq, same scope);
//   - an observed issue that is not declared fails the scenario — a tampered
//     chain must disclose its problems, and an undeclared problem must never
//     be silently accepted.
//
// Removing this comparison would let a scenario pass while the projector
// reported a problem nobody declared, so the benchmark tests pin the
// behaviour from both sides.
func compareProjectionIssues(expected []ExpectedProjectionIssue, observed []ProjectionIssue, fail func(string, ...any), result *ScenarioResult) {
	matched := make([]bool, len(expected))
	for _, issue := range observed {
		result.ProjectionIssues = append(result.ProjectionIssues, issue)
		covered := false
		for i, want := range expected {
			if matched[i] {
				continue
			}
			if want.Code == issue.Code && want.Seq == issue.Seq && want.Scope == issue.Scope {
				matched[i] = true
				covered = true
				break
			}
		}
		if !covered {
			fail("undeclared projection issue: scope=%s seq=%d code=%s", issue.Scope, issue.Seq, issue.Code)
		}
	}
	for i, want := range expected {
		if !matched[i] {
			fail("expected projection issue not observed: scope=%s seq=%d code=%s", want.Scope, want.Seq, want.Code)
		}
	}
}

// rollbackTargetKey identifies one saved rollback target (scope + version).
func rollbackTargetKey(scope string, version int64) string {
	return scope + "\x00" + strconv.FormatInt(version, 10)
}

// scenarioCorruptValue returns the replacement value of a corruption (a
// deterministic placeholder when the scenario does not pin one).
func scenarioCorruptValue(corrupt *ScenarioCorruption, placeholder string) string {
	if corrupt != nil {
		if value := strings.TrimSpace(corrupt.Value); value != "" {
			return value
		}
	}
	return placeholder
}
