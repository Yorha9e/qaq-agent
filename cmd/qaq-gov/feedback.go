package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

const feedbackShadowBoundary = "shadow only: applied_to_runtime=false; baseline vector/recall indexes have no invalidation target; automatic actions remain frozen"

// feedbackShadowGate 读取 [beta].feedback_shadow，与 server 端一致地 fail-closed。
//
// 规则：
//   - 显式 -config：读取失败即报错；feedback_shadow=false 即拒绝；
//   - 未给 -config：回落当前目录 config.toml（存在才读）；
//   - 仍读不到（文件不存在/无法解析）→ **无法确认 shadow 是否开启** → 拒绝；
//   - -allow-shadow-disabled 是**显式 operator override**：越过上面的拒绝并在产物里留痕。
//
// 返回 (enabled, configPath, overrideUsed, error)。
func feedbackShadowGate(configPath string, allowDisabled bool) (bool, string, bool, error) {
	path := strings.TrimSpace(configPath)
	explicit := path != ""
	if path == "" {
		if _, err := os.Stat(defaultBetaConfigPath); err == nil {
			path = defaultBetaConfigPath
		}
	}
	if path == "" {
		if allowDisabled {
			return false, "", true, nil
		}
		return false, "", false, fmt.Errorf(
			"feedback: cannot verify [beta].feedback_shadow: pass -config <file> (or -allow-shadow-disabled as an explicit operator override)")
	}
	enabled, err := feedbackShadowEnabledFromConfig(path)
	if err != nil {
		if explicit {
			return false, path, false, err
		}
		if allowDisabled {
			return false, path, true, nil
		}
		return false, path, false, err
	}
	if !enabled {
		if allowDisabled {
			return false, path, true, nil
		}
		return false, path, false, fmt.Errorf(
			"feedback: [beta] feedback_shadow=false in %s: the feedback shadow is disabled "+
				"(server refuses the same operations; use -allow-shadow-disabled as an explicit operator override)", path)
	}
	return true, path, false, nil
}

// feedbackShadowEnabledFromConfig 只读 [beta].feedback_shadow。
//
// 不用 config.Load：整份配置的合法性（llm/embedding 必填等）与本开关无关，
// CLI 的 shadow 门只需要这一个键。
func feedbackShadowEnabledFromConfig(path string) (bool, error) {
	var raw struct {
		Beta struct {
			FeedbackShadow bool `toml:"feedback_shadow"`
		} `toml:"beta"`
	}
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return false, fmt.Errorf("feedback: decode %s: %w", path, err)
	}
	return raw.Beta.FeedbackShadow, nil
}

func cmdFeedbackReplay(args []string) error {
	fs := flag.NewFlagSet("feedback-replay", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite path (required)")
	scope := fs.String("scope", "", "feedback scope")
	traceID := fs.String("trace-id", "", "trace_id filter")
	doc := fs.String("doc", "", "document path filter")
	entity := fs.String("entity", "", "entity_id filter")
	strict := fs.Bool("strict-snapshot", false, "快照不完整（WAL 非空 = 存在未 checkpoint 的已提交事务）时直接失败，不产出报告")
	out := fs.String("out", "bench-results/feedback-shadow/replay.json", "JSON output")
	outMD := fs.String("out-md", "", "Markdown output (default <out>.md)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dbPath) == "" {
		return fmt.Errorf("feedback-replay: -db required")
	}
	st, err := store.OpenReadOnly(*dbPath)
	if err != nil {
		return err
	}
	// 快照完整性：WAL 模式下「已提交但未 checkpoint」的事务只在 -wal sidecar 里，
	// 只读方可能**静默少读**（WAL 非空即命中；WAL 缺失/为空 = 已 checkpoint = 完整）。
	// 这里显式披露（并支持 -strict-snapshot 直接阻断）。
	snapshot, snapErr := store.InspectSnapshot(st, *dbPath)
	if snapErr != nil {
		_ = st.Close()
		return snapErr
	}
	warning := snapshot.Warning()
	if warning != "" && *strict {
		_ = st.Close()
		return fmt.Errorf("feedback-replay: strict snapshot: %s", warning)
	}
	records, bindings, loadErr := loadFeedbackCLIInputs(st)
	closeErr := st.Close()
	if loadErr != nil {
		return loadErr
	}
	if closeErr != nil {
		return closeErr
	}
	report, replayErr := fb.Replay(records, bindings, fb.ReplayFilter{
		Scope: strings.TrimSpace(*scope), TraceID: strings.TrimSpace(*traceID),
		Doc: strings.TrimSpace(*doc), EntityID: strings.TrimSpace(*entity),
	})
	payload := feedbackReplayReport{
		ReplayReport:    report,
		SnapshotWarning: warning,
		StrictSnapshot:  *strict,
		DBPath:          *dbPath,
	}
	jsonPath, mdPath := feedbackOutputPaths(*out, *outMD)
	if err := writeJSONAtomic(jsonPath, payload); err != nil {
		return err
	}
	if err := writeTextAtomic(mdPath, renderFeedbackReplayMarkdown(payload)); err != nil {
		return err
	}
	summary := map[string]any{
		"cmd": "feedback-replay", "db": *dbPath, "chain_verified": report.ChainVerified,
		"items": len(report.Items), "states": len(report.States),
		"fail_closed": report.FailClosed, "mismatches": len(report.Mismatches),
		"strict_snapshot": *strict, "out": jsonPath, "out_md": mdPath,
	}
	if warning != "" {
		// 快照警告也进 stdout 摘要：不静默少读（stdout 仍然只有一行 JSON）。
		summary["snapshot_warning"] = warning
	}
	emit(summary)
	if warning != "" {
		fmt.Fprintln(os.Stderr, "WARNING: "+warning)
	}
	if replayErr != nil {
		return replayErr
	}
	return nil
}

func cmdFeedbackGate(args []string) error {
	fs := flag.NewFlagSet("feedback-gate", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite path (required)")
	baselinePath := fs.String("baseline", "", "baseline metrics JSON (required)")
	candidatePath := fs.String("candidate", "", "candidate metrics JSON (required)")
	scope := fs.String("scope", "", "feedback scope (required)")
	stateVersion := fs.Int64("state-version", -1, "expected active state version (required)")
	coreDiffCount := fs.Int("core-diff-count", 0, "frozen core behavior diff count (must be 0 to pass)")
	actor := fs.String("actor", "", "audit actor (required)")
	reason := fs.String("reason", "", "audit reason")
	idempotencyKey := fs.String("idempotency-key", "", "optional explicit idempotency key")
	configPath := fs.String("config", "", "config.toml（读取 [beta].feedback_shadow；未给时回落 ./config.toml）")
	allowShadowDisabled := fs.Bool("allow-shadow-disabled", false, "operator override：即使 [beta].feedback_shadow=false 也继续（产物留痕）")
	out := fs.String("out", "bench-results/feedback-shadow/feedback-gate.json", "JSON output")
	outMD := fs.String("out-md", "", "Markdown output (default <out>.md)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dbPath) == "" || strings.TrimSpace(*baselinePath) == "" || strings.TrimSpace(*candidatePath) == "" ||
		strings.TrimSpace(*scope) == "" || *stateVersion < 0 || strings.TrimSpace(*actor) == "" {
		return fmt.Errorf("feedback-gate: -db -baseline -candidate -scope -state-version -actor required")
	}
	// 与 server 一致：[beta] feedback_shadow 关闭时拒绝写回归事件（fail-closed）。
	shadowEnabled, shadowConfig, shadowOverride, err := feedbackShadowGate(*configPath, *allowShadowDisabled)
	if err != nil {
		return err
	}
	baseline, baselineSchema, err := loadFeedbackMetricsSchema(*baselinePath)
	if err != nil {
		return err
	}
	candidate, candidateSchema, err := loadFeedbackMetricsSchema(*candidatePath)
	if err != nil {
		return err
	}
	normalizedScope, err := fb.NormalizeScope(*scope)
	if err != nil {
		return err
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	records, bindings, projection, err := loadFeedbackCLIProjection(st)
	if err != nil {
		_ = st.Close()
		return err
	}
	result := fb.EvaluateGate(fb.GateInput{
		Baseline: baseline, Candidate: candidate, CoreDiffCount: *coreDiffCount,
		StaleBinding: projection.HasStaleBinding(normalizedScope),
	})
	event := fb.Event{
		Op: fb.OpFeedbackRegression, SchemaVersion: fb.SchemaVersion, FeedbackScope: normalizedScope,
		ExpectedStateVersion: *stateVersion, ExpectedStateVersionSet: true,
		Baseline: &baseline, Candidate: &candidate,
		BaselineSchemaVersion: baselineSchema, CandidateSchemaVersion: candidateSchema,
		CoreDiffCount: *coreDiffCount, Verdict: result.Verdict, Reason: *reason,
		StaleBinding: projection.HasStaleBinding(normalizedScope), Actor: *actor,
		Timestamp: time.Now().UnixMilli(), IdempotencyKey: *idempotencyKey,
		ReasonCodes: append([]string(nil), result.Reasons...),
	}
	key, err := fb.IdempotencyKey(event)
	if err != nil {
		_ = st.Close()
		return err
	}
	event.IdempotencyKey = key
	seq, idempotent := int64(0), false
	if existing, ok, err := st.EventByIdempotencyKey(normalizedScope, key); err != nil {
		_ = st.Close()
		return err
	} else if ok {
		prior, err := decodeFeedbackCLIEvent(existing.Payload)
		if err != nil {
			_ = st.Close()
			return err
		}
		if err := sameFeedbackCLIRequest(prior, event); err != nil {
			_ = st.Close()
			return err
		}
		event = prior
		seq = existing.Seq
		idempotent = true
	} else {
		current := int64(0)
		if state, ok := projection.StateFor(normalizedScope); ok {
			current = state.StateVersion
		}
		if current != *stateVersion {
			_ = st.Close()
			return fmt.Errorf("feedback-gate: state_version=%d current=%d", *stateVersion, current)
		}
		lastSeq := lastFeedbackCLIRecordSeq(records)
		prospective := fb.Record{Seq: lastSeq + 1, Actor: *actor, Event: event}
		projected, err := fb.Project(append(append([]fb.Record(nil), records...), prospective), bindings)
		if err != nil {
			_ = st.Close()
			return err
		}
		if err := ensureFeedbackCLIProjection(projected); err != nil {
			_ = st.Close()
			return err
		}
		state, ok := projected.StateFor(normalizedScope)
		if !ok {
			_ = st.Close()
			return fmt.Errorf("feedback-gate: projected scope missing")
		}
		event.StateVersion = state.StateVersion
		event.StateHash = state.StateHash
		event.DerivedFromSeq = state.DerivedFromSeq
		event.Applied = result.Verdict == fb.VerdictPass
		payload, err := json.Marshal(event)
		if err != nil {
			_ = st.Close()
			return err
		}
		appended, _, err := st.AppendEventIdempotentIfSeq(normalizedScope, key, *actor, string(payload), lastSeq)
		if err != nil {
			_ = st.Close()
			return err
		}
		seq = appended.Seq
	}
	if err := st.VerifyChain(); err != nil {
		_ = st.Close()
		return err
	}
	closeErr := st.Close()
	if closeErr != nil {
		return closeErr
	}

	// Recompute from the recorded arms for both new and idempotent paths.
	recordedResult := fb.EvaluateGate(fb.GateInput{
		Baseline: *event.Baseline, Candidate: *event.Candidate,
		CoreDiffCount: event.CoreDiffCount, StaleBinding: event.StaleBinding,
	})
	report := feedbackGateReport{
		SchemaVersion: fb.SchemaVersion, Scope: normalizedScope, Actor: *actor, Reason: *reason,
		Baseline: *event.Baseline, Candidate: *event.Candidate, CoreDiffCount: event.CoreDiffCount,
		BaselineSchema: event.BaselineSchemaVersion, CandidateSchema: event.CandidateSchemaVersion,
		Verdict: recordedResult.Verdict, Reasons: recordedResult.Reasons, Checks: recordedResult.Checks,
		StateVersion: event.StateVersion, StateHash: event.StateHash,
		ShadowValidated: recordedResult.Verdict == fb.VerdictPass, AppliedToRuntime: false,
		Seq: seq, Idempotent: idempotent, Boundary: feedbackShadowBoundary,
		ShadowEnabled: shadowEnabled, ShadowOverride: shadowOverride, ShadowConfig: shadowConfig,
	}
	jsonPath, mdPath := feedbackOutputPaths(*out, *outMD)
	if err := writeJSONAtomic(jsonPath, report); err != nil {
		return err
	}
	if err := writeTextAtomic(mdPath, renderFeedbackGateMarkdown(report)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "feedback-gate", "db": *dbPath, "scope": normalizedScope, "verdict": report.Verdict,
		"state_version": report.StateVersion, "state_hash": report.StateHash,
		"shadow_validated": report.ShadowValidated, "applied_to_runtime": false,
		"seq": seq, "idempotent": idempotent, "out": jsonPath, "out_md": mdPath,
	})
	return nil
}

func cmdFeedbackRollback(args []string) error {
	fs := flag.NewFlagSet("feedback-rollback", flag.ContinueOnError)
	dbPath := fs.String("db", "", "SQLite path (required)")
	scope := fs.String("scope", "", "feedback scope (required)")
	toVersion := fs.Int64("to-version", -1, "target historical state version (required)")
	actor := fs.String("actor", "", "audit actor (required)")
	reason := fs.String("reason", "", "audit reason")
	expectedStateVersion := fs.Int64("expected-state-version", -1, "optional current state version precondition")
	idempotencyKey := fs.String("idempotency-key", "", "optional explicit idempotency key")
	configPath := fs.String("config", "", "config.toml（读取 [beta].feedback_shadow；未给时回落 ./config.toml）")
	allowShadowDisabled := fs.Bool("allow-shadow-disabled", false, "operator override：即使 [beta].feedback_shadow=false 也继续（产物留痕）")
	out := fs.String("out", "bench-results/feedback-shadow/feedback-rollback.json", "JSON output")
	outMD := fs.String("out-md", "", "Markdown output (default <out>.md)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dbPath) == "" || strings.TrimSpace(*scope) == "" || *toVersion < 0 || strings.TrimSpace(*actor) == "" {
		return fmt.Errorf("feedback-rollback: -db -scope -to-version -actor required")
	}
	// 与 server 一致：[beta] feedback_shadow 关闭时拒绝写 rollback 事件（fail-closed）。
	shadowEnabled, shadowConfig, shadowOverride, err := feedbackShadowGate(*configPath, *allowShadowDisabled)
	if err != nil {
		return err
	}
	normalizedScope, err := fb.NormalizeScope(*scope)
	if err != nil {
		return err
	}
	expected := int64(0)
	if *expectedStateVersion >= 0 {
		expected = *expectedStateVersion
	}
	keyEvent := fb.Event{
		Op: fb.OpFeedbackRollback, SchemaVersion: fb.SchemaVersion, FeedbackScope: normalizedScope,
		RollbackTo: *toVersion, ExpectedStateVersion: expected,
		ExpectedStateVersionSet: *expectedStateVersion >= 0,
		Reason:                  *reason, IdempotencyKey: *idempotencyKey,
	}
	key, err := fb.IdempotencyKey(keyEvent)
	if err != nil {
		return err
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	seq, idempotent := int64(0), false
	event := keyEvent
	if existing, ok, err := st.EventByIdempotencyKey(normalizedScope, key); err != nil {
		_ = st.Close()
		return err
	} else if ok {
		prior, err := decodeFeedbackCLIEvent(existing.Payload)
		if err != nil {
			_ = st.Close()
			return err
		}
		if err := sameFeedbackCLIRequest(prior, keyEvent); err != nil {
			_ = st.Close()
			return err
		}
		event = prior
		seq = existing.Seq
		idempotent = true
	} else {
		records, bindings, projection, err := loadFeedbackCLIProjection(st)
		if err != nil {
			_ = st.Close()
			return err
		}
		if *expectedStateVersion >= 0 {
			current := int64(0)
			if state, ok := projection.StateFor(normalizedScope); ok {
				current = state.StateVersion
			}
			if current != expected {
				_ = st.Close()
				return fmt.Errorf("feedback-rollback: expected_state_version=%d current=%d", expected, current)
			}
		}
		target, ok := projection.HistoryFor(normalizedScope, *toVersion)
		if !ok {
			if *toVersion != 0 {
				_ = st.Close()
				return fmt.Errorf("feedback-rollback: target version %d not found", *toVersion)
			}
			target = fb.EmptyState(normalizedScope)
		}
		event = fb.Event{
			Op: fb.OpFeedbackRollback, SchemaVersion: fb.SchemaVersion, FeedbackScope: normalizedScope,
			RollbackTo: *toVersion, ExpectedStateVersion: expected,
			ExpectedStateVersionSet: *expectedStateVersion >= 0,
			StateVersion:            target.StateVersion, StateHash: target.StateHash, DerivedFromSeq: target.DerivedFromSeq,
			Applied: true, Reason: *reason, Actor: *actor, Timestamp: time.Now().UnixMilli(),
			IdempotencyKey: key, ReasonCodes: []string{},
		}
		lastSeq := lastFeedbackCLIRecordSeq(records)
		prospective := fb.Record{Seq: lastSeq + 1, Actor: *actor, Event: event}
		if _, err := fb.Project(append(append([]fb.Record(nil), records...), prospective), bindings); err != nil {
			_ = st.Close()
			return err
		}
		payload, err := json.Marshal(event)
		if err != nil {
			_ = st.Close()
			return err
		}
		appended, _, err := st.AppendEventIdempotentIfSeq(normalizedScope, key, *actor, string(payload), lastSeq)
		if err != nil {
			_ = st.Close()
			return err
		}
		seq = appended.Seq
	}
	if err := st.VerifyChain(); err != nil {
		_ = st.Close()
		return err
	}
	closeErr := st.Close()
	if closeErr != nil {
		return closeErr
	}
	report := feedbackRollbackReport{
		SchemaVersion: fb.SchemaVersion, Scope: normalizedScope, Actor: *actor, Reason: *reason,
		RollbackTo: event.RollbackTo, StateVersion: event.StateVersion, StateHash: event.StateHash,
		DerivedFromSeq: event.DerivedFromSeq, AppliedToRuntime: false,
		Seq: seq, Idempotent: idempotent, Boundary: feedbackShadowBoundary,
		ShadowEnabled: shadowEnabled, ShadowOverride: shadowOverride, ShadowConfig: shadowConfig,
	}
	jsonPath, mdPath := feedbackOutputPaths(*out, *outMD)
	if err := writeJSONAtomic(jsonPath, report); err != nil {
		return err
	}
	if err := writeTextAtomic(mdPath, renderFeedbackRollbackMarkdown(report)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "feedback-rollback", "db": *dbPath, "scope": normalizedScope,
		"rollback_to": report.RollbackTo, "state_version": report.StateVersion, "state_hash": report.StateHash,
		"applied_to_runtime": false, "seq": seq, "idempotent": idempotent, "out": jsonPath, "out_md": mdPath,
	})
	return nil
}

type feedbackGateReport struct {
	SchemaVersion    string           `json:"schema_version"`
	Scope            string           `json:"scope"`
	Actor            string           `json:"actor"`
	Reason           string           `json:"reason,omitempty"`
	Baseline         fb.Metrics       `json:"baseline"`
	Candidate        fb.Metrics       `json:"candidate"`
	BaselineSchema   string           `json:"baseline_schema_version"`
	CandidateSchema  string           `json:"candidate_schema_version"`
	CoreDiffCount    int              `json:"core_diff_count"`
	Verdict          string           `json:"verdict"`
	Reasons          []string         `json:"reasons"`
	Checks           []fb.MetricCheck `json:"checks"`
	StateVersion     int64            `json:"state_version"`
	StateHash        string           `json:"state_hash"`
	ShadowValidated  bool             `json:"shadow_validated"`
	AppliedToRuntime bool             `json:"applied_to_runtime"`
	Seq              int64            `json:"seq"`
	Idempotent       bool             `json:"idempotent"`
	Boundary         string           `json:"boundary"`
	// ShadowEnabled/ShadowOverride/ShadowConfig 记录 [beta].feedback_shadow 门的结果：
	// enabled=配置已开启；override=operator 显式越过（产物必须留痕）。
	ShadowEnabled  bool   `json:"shadow_enabled"`
	ShadowOverride bool   `json:"shadow_override"`
	ShadowConfig   string `json:"shadow_config,omitempty"`
}

type feedbackRollbackReport struct {
	SchemaVersion    string `json:"schema_version"`
	Scope            string `json:"scope"`
	Actor            string `json:"actor"`
	Reason           string `json:"reason,omitempty"`
	RollbackTo       int64  `json:"rollback_to"`
	StateVersion     int64  `json:"state_version"`
	StateHash        string `json:"state_hash"`
	DerivedFromSeq   int64  `json:"derived_from_seq"`
	AppliedToRuntime bool   `json:"applied_to_runtime"`
	Seq              int64  `json:"seq"`
	Idempotent       bool   `json:"idempotent"`
	Boundary         string `json:"boundary"`
	// ShadowEnabled/ShadowOverride/ShadowConfig 记录 [beta].feedback_shadow 门的结果。
	ShadowEnabled  bool   `json:"shadow_enabled"`
	ShadowOverride bool   `json:"shadow_override"`
	ShadowConfig   string `json:"shadow_config,omitempty"`
}

// feedbackReplayReport 是 replay 的产物：审计时间线 + 快照完整性信号。
type feedbackReplayReport struct {
	fb.ReplayReport
	// SnapshotWarning 非空表示本次读取可能**少读**（WAL 未 checkpoint）。
	SnapshotWarning string `json:"snapshot_warning,omitempty"`
	StrictSnapshot  bool   `json:"strict_snapshot"`
	DBPath          string `json:"db,omitempty"`
}

// loadFeedbackMetrics reads a gate-metrics arm and validates it strictly.
//
// The gate input contract (BUILD-CONTRACT-FEEDBACK-SHADOW §8.1) is explicit:
// the document MUST carry a known schema marker, every metric field MUST be
// present, questions MUST be > 0 and the counts MUST be sane. A stale
// document (e.g. the v1 {run_meta,metrics,class_report} wrapper) or a partial
// document would otherwise be read as an all-zero arm — and two all-zero arms
// compare equal, which is a **false pass**. Such a document is rejected here
// (the gate never sees a zero arm).
func loadFeedbackMetrics(path string) (fb.Metrics, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fb.Metrics{}, err
	}
	metrics, err := fb.ParseGateMetrics(data)
	if err != nil {
		return fb.Metrics{}, fmt.Errorf("feedback-gate: %s: %w", path, err)
	}
	return metrics, nil
}

// loadFeedbackMetricsSchema reads a gate-metrics arm and returns it together
// with its contract marker (for the audit trail).
func loadFeedbackMetricsSchema(path string) (fb.Metrics, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fb.Metrics{}, "", err
	}
	metrics, err := fb.ParseGateMetrics(data)
	if err != nil {
		return fb.Metrics{}, "", fmt.Errorf("feedback-gate: %s: %w", path, err)
	}
	var header struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return fb.Metrics{}, "", fmt.Errorf("feedback-gate: %s: %w", path, err)
	}
	return metrics, strings.TrimSpace(header.SchemaVersion), nil
}

func loadFeedbackCLIInputs(st *store.Store) ([]fb.Record, map[string]fb.Binding, error) {
	if err := st.VerifyChain(); err != nil {
		return nil, nil, err
	}
	rows, err := st.LoadEvents()
	if err != nil {
		return nil, nil, err
	}
	records := make([]fb.Record, 0, len(rows))
	for _, row := range rows {
		var head struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal([]byte(row.Payload), &head); err != nil {
			return nil, nil, fmt.Errorf("feedback: decode event seq=%d: %w", row.Seq, err)
		}
		event := fb.Event{Op: head.Op}
		if head.Op == "" {
			event.Op = "other"
		}
		if head.Op == fb.OpFeedback || head.Op == fb.OpFeedbackRegression || head.Op == fb.OpFeedbackRollback {
			if err := json.Unmarshal([]byte(row.Payload), &event); err != nil {
				return nil, nil, fmt.Errorf("feedback: decode event seq=%d: %w", row.Seq, err)
			}
			if event.SchemaVersion != "" && event.SchemaVersion != fb.SchemaVersion {
				return nil, nil, fmt.Errorf("feedback: unsupported schema at seq=%d: %s", row.Seq, event.SchemaVersion)
			}
		}
		records = append(records, fb.Record{
			Seq: row.Seq, WallTs: row.WallTs, Actor: row.Actor, Payload: row.Payload,
			PrevHash: row.PrevHash, Hash: row.Hash, Event: event,
		})
	}
	bindings, err := loadFeedbackCLIBindings(st)
	if err != nil {
		return nil, nil, err
	}
	return records, bindings, nil
}

func loadFeedbackCLIProjection(st *store.Store) ([]fb.Record, map[string]fb.Binding, *fb.Projection, error) {
	records, bindings, err := loadFeedbackCLIInputs(st)
	if err != nil {
		return nil, nil, nil, err
	}
	projection, err := fb.Project(records, bindings)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := ensureFeedbackCLIProjection(projection); err != nil {
		return nil, nil, nil, err
	}
	return records, bindings, projection, nil
}

// loadFeedbackCLIBindings indexes the CURRENT entries by (scope, ref).
//
// Same rule as the server: a re-ingest/entry edit replaces the entry at the
// ref, so the binding must be looked up by ref (not by the recorded entry id)
// for STALE_BINDING to be reachable.
func loadFeedbackCLIBindings(st *store.Store) (map[string]fb.Binding, error) {
	entries, err := st.AllEntries()
	if err != nil {
		return nil, err
	}
	snapshots := make([]fb.EntrySnapshot, 0, len(entries))
	for _, entry := range entries {
		snapshots = append(snapshots, fb.EntrySnapshot{
			EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID,
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), Doc: entry.Path,
			Status: entry.Status,
		})
	}
	return fb.BuildBindings(snapshots), nil
}

func ensureFeedbackCLIProjection(projection *fb.Projection) error {
	for _, issue := range projection.Issues {
		if issue.Code == fb.ReasonStateHashMismatch {
			return fmt.Errorf("feedback: replay state mismatch at seq=%d scope=%s", issue.Seq, issue.Scope)
		}
	}
	return nil
}

func decodeFeedbackCLIEvent(payload string) (fb.Event, error) {
	var event fb.Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return fb.Event{}, err
	}
	return event, nil
}

func sameFeedbackCLIRequest(existing, requested fb.Event) error {
	if existing.Op != requested.Op {
		return fmt.Errorf("feedback: idempotency key reused for a different operation")
	}
	left, err := fb.CanonicalIdempotencyKey(existing)
	if err != nil {
		return err
	}
	right, err := fb.CanonicalIdempotencyKey(requested)
	if err != nil {
		return err
	}
	if left != right {
		return fmt.Errorf("feedback: idempotency key reused with a different request")
	}
	return nil
}

func lastFeedbackCLIRecordSeq(records []fb.Record) int64 {
	var last int64
	for _, record := range records {
		if record.Seq > last {
			last = record.Seq
		}
	}
	return last
}

func feedbackOutputPaths(out, outMD string) (string, string) {
	if strings.TrimSpace(out) == "" {
		out = "bench-results/feedback-shadow/replay.json"
	}
	if strings.TrimSpace(outMD) == "" {
		outMD = strings.TrimSuffix(out, filepath.Ext(out)) + ".md"
	}
	return out, outMD
}

func renderFeedbackReplayMarkdown(report feedbackReplayReport) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Feedback Shadow Replay")
	fmt.Fprintf(&b, "\n- chain_verified: `%t`\n- items: `%d`\n- fail_closed: `%t`\n",
		report.ChainVerified, len(report.Items), report.FailClosed)
	fmt.Fprintf(&b, "- boundary: %s\n", feedbackShadowBoundary)
	if report.SnapshotWarning != "" {
		fmt.Fprintf(&b, "- **snapshot_warning**: %s\n", report.SnapshotWarning)
	}
	if len(report.Mismatches) > 0 {
		fmt.Fprintln(&b, "\n## Mismatches (fail-closed)")
		for _, mismatch := range report.Mismatches {
			fmt.Fprintf(&b, "- scope=%s seq=%d code=%s: %s\n", mismatch.Scope, mismatch.Seq, mismatch.Code, mismatch.Message)
		}
	}
	scopes := make([]string, 0, len(report.States))
	for scope := range report.States {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	if len(scopes) > 0 {
		fmt.Fprintln(&b, "\n## States")
		for _, scope := range scopes {
			state := report.States[scope]
			fmt.Fprintf(&b, "- `%s`: version=%d derived_from_seq=%d hash=`%s`\n", scope, state.StateVersion, state.DerivedFromSeq, state.StateHash)
		}
	}
	fmt.Fprintln(&b, "\n## Timeline")
	for _, item := range report.Items {
		fmt.Fprintf(&b, "- seq=%d kind=%s scope=%s trace=%s state_version=%d verdict=%s rollback_to=%d reasons=%s\n",
			item.Seq, item.Kind, item.Scope, item.TraceID, item.StateVersion, item.Verdict, item.RollbackTo, strings.Join(item.ReasonCodes, ","))
	}
	return b.String()
}

func renderFeedbackGateMarkdown(report feedbackGateReport) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Feedback Shadow Regression Gate")
	fmt.Fprintf(&b, "\n- scope: `%s`\n- actor: `%s`\n- verdict: **%s**\n- state_version: `%d`\n- state_hash: `%s`\n", report.Scope, report.Actor, report.Verdict, report.StateVersion, report.StateHash)
	fmt.Fprintf(&b, "- shadow_validated: `%t`\n- applied_to_runtime: `false`\n- boundary: %s\n", report.ShadowValidated, report.Boundary)
	if len(report.Reasons) > 0 {
		fmt.Fprintf(&b, "- reasons: `%s`\n", strings.Join(report.Reasons, ", "))
	}
	fmt.Fprintln(&b, "\n| metric | rule | baseline | candidate | pass | reason |")
	fmt.Fprintln(&b, "|---|---|---|---|---|---|")
	for _, check := range report.Checks {
		fmt.Fprintf(&b, "| %s | %s | %d/%d | %d/%d | %t | %s |\n", check.Name, check.Rule, check.Baseline.Num, check.Baseline.Den, check.Candidate.Num, check.Candidate.Den, check.Passed, check.Reason)
	}
	return b.String()
}

func renderFeedbackRollbackMarkdown(report feedbackRollbackReport) string {
	return fmt.Sprintf("# Feedback Shadow Rollback\n\n- scope: `%s`\n- actor: `%s`\n- rollback_to: `%d`\n- state_version: `%d`\n- state_hash: `%s`\n- derived_from_seq: `%d`\n- applied_to_runtime: `false`\n- boundary: %s\n",
		report.Scope, report.Actor, report.RollbackTo, report.StateVersion, report.StateHash, report.DerivedFromSeq, report.Boundary)
}
