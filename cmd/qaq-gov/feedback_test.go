package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// feedbackCLIMetricsDocument is a gate-metrics document: the metric fields are
// flattened at the top level and the contract marker is explicit (the gate
// rejects a document without it).
type feedbackCLIMetricsDocument struct {
	SchemaVersion string `json:"schema_version"`
	fb.Metrics
}

func writeFeedbackCLIMetrics(t *testing.T, path string, metrics fb.Metrics) {
	t.Helper()
	data, err := json.Marshal(feedbackCLIMetricsDocument{
		SchemaVersion: fb.GateMetricsSchemaV2, Metrics: metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func feedbackCLIMetrics() fb.Metrics {
	good := fb.Metric{Num: 8, Den: 10}
	bad := fb.Metric{Num: 1, Den: 10}
	return fb.Metrics{
		Questions: 10, GT: good, CurrentRecall: good, MachineOK: good, A0: good, A3: good, A4: good,
		CrossTalk: bad, OutDomain: bad, Noise: bad, InPlaceUnused: bad,
	}
}

// writeFeedbackCLIConfig 写一份只含 [beta].feedback_shadow 的配置。
//
// CLI 的 shadow 门只读这一个键（不强制整份配置合法），所以测试配置可以最小化。
func writeFeedbackCLIConfig(t *testing.T, enabled bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "[beta]\nfeedback_shadow = false\n"
	if enabled {
		body = "[beta]\nfeedback_shadow = true\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func seedFeedbackCLIDBOpen(t *testing.T) (string, string, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "feedback.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := store.EntryRow{
		ID: "e_1", ContentHash: "hash_1", Path: "docs/a.md", Section: "S", BlockIdx: 0,
		Text: "timeout = 60", Scope: "project:proj-alpha", ProjectID: "proj-alpha",
		Status: model.StatusActive, SourceType: model.SourceFormal, Version: 1,
	}
	if _, err := st.InsertEntry(entry); err != nil {
		t.Fatal(err)
	}
	events := []fb.Event{
		{Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp, TraceID: "trace-1", EntityID: "ent", FeedbackScope: entry.Scope, TargetRefs: []fb.TargetRef{{Ref: "docs/a.md#S~0", EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: 1, Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path}}},
		{Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeConfirm, TraceID: "trace-1", EntityID: "ent", FeedbackScope: entry.Scope, ExpectedAction: "A3", TargetRefs: []fb.TargetRef{{Ref: "docs/a.md#S~0", EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: 1, Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path}}},
	}
	for _, event := range events {
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.AppendEventIdempotent(entry.Scope, event.Type, "alice", string(payload)); err != nil {
			t.Fatal(err)
		}
	}
	return path, entry.Scope, st
}

// seedFeedbackCLIDB 与 seedFeedbackCLIDBOpen 相同，但**关闭** store：
// 健康关闭的库 = 已 checkpoint = 快照完整（strict 必须通过）。
func seedFeedbackCLIDB(t *testing.T) (string, string) {
	t.Helper()
	path, scope, st := seedFeedbackCLIDBOpen(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return path, scope
}

func TestFeedbackCLIReplayGateRollbackEndToEnd(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	configPath := writeFeedbackCLIConfig(t, true)
	dir := t.TempDir()
	replayPath := filepath.Join(dir, "replay.json")
	stdout, err := captureGovStdout(t, func() error {
		return cmdFeedbackReplay([]string{"-db", dbPath, "-scope", scope, "-trace-id", "trace-1", "-out", replayPath})
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("feedback-replay stdout must be one JSON line: %q", stdout)
	}
	replayData, err := os.ReadFile(replayPath)
	if err != nil {
		t.Fatal(err)
	}
	var replay fb.ReplayReport
	if err := json.Unmarshal(replayData, &replay); err != nil {
		t.Fatal(err)
	}
	if !replay.ChainVerified || len(replay.Items) != 4 {
		t.Fatalf("replay report wrong: %+v", replay)
	}
	if _, err := os.Stat(strings.TrimSuffix(replayPath, ".json") + ".md"); err != nil {
		t.Fatalf("replay markdown missing: %v", err)
	}

	metrics := feedbackCLIMetrics()
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeFeedbackCLIMetrics(t, baselinePath, metrics)
	writeFeedbackCLIMetrics(t, candidatePath, metrics)
	gatePath := filepath.Join(dir, "gate.json")
	gateArgs := []string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath, "-scope", scope, "-state-version", "2", "-actor", "alice", "-reason", "pass demo", "-config", configPath, "-out", gatePath}
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackGate(gateArgs) }); err != nil {
		t.Fatal(err)
	}
	gateData, _ := os.ReadFile(gatePath)
	var gate feedbackGateReport
	if err := json.Unmarshal(gateData, &gate); err != nil {
		t.Fatal(err)
	}
	if gate.Verdict != fb.VerdictPass || !gate.ShadowValidated || gate.AppliedToRuntime || gate.StateVersion != 3 {
		t.Fatalf("gate pass report wrong: %+v", gate)
	}

	// Same explicit request after state advanced must return the original seq.
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackGate(gateArgs) }); err != nil {
		t.Fatalf("idempotent gate retry: %v", err)
	}
	gateData, _ = os.ReadFile(gatePath)
	if err := json.Unmarshal(gateData, &gate); err != nil {
		t.Fatal(err)
	}
	if !gate.Idempotent {
		t.Fatalf("gate retry must be idempotent: %+v", gate)
	}

	candidate := metrics
	candidate.GT.Num = 7
	writeFeedbackCLIMetrics(t, candidatePath, candidate)
	failPath := filepath.Join(dir, "gate-fail.json")
	if _, err := captureGovStdout(t, func() error {
		return cmdFeedbackGate([]string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath, "-scope", scope, "-state-version", "3", "-actor", "alice", "-reason", "fail demo", "-config", configPath, "-out", failPath})
	}); err != nil {
		t.Fatal(err)
	}
	failData, _ := os.ReadFile(failPath)
	var failed feedbackGateReport
	if err := json.Unmarshal(failData, &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Verdict != fb.VerdictFail || failed.ShadowValidated || failed.StateVersion != 3 {
		t.Fatalf("gate fail report wrong: %+v", failed)
	}

	rollbackPath := filepath.Join(dir, "rollback.json")
	if _, err := captureGovStdout(t, func() error {
		return cmdFeedbackRollback([]string{"-db", dbPath, "-scope", scope, "-to-version", "1", "-actor", "alice", "-reason", "rollback demo", "-config", configPath, "-out", rollbackPath})
	}); err != nil {
		t.Fatal(err)
	}
	rollbackData, _ := os.ReadFile(rollbackPath)
	var rollback feedbackRollbackReport
	if err := json.Unmarshal(rollbackData, &rollback); err != nil {
		t.Fatal(err)
	}
	if rollback.RollbackTo != 1 || rollback.StateVersion != 1 || rollback.AppliedToRuntime {
		t.Fatalf("rollback report wrong: %+v", rollback)
	}

	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	records, bindings, err := loadFeedbackCLIInputs(st)
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	projection, err := fb.Project(records, bindings)
	if err != nil {
		t.Fatal(err)
	}
	target, ok := projection.HistoryFor(scope, 1)
	if !ok || target.StateHash != rollback.StateHash {
		t.Fatalf("rollback hash mismatch: report=%s target=%+v", rollback.StateHash, target)
	}
	replayAfter, err := fb.Replay(records, bindings, fb.ReplayFilter{Scope: scope})
	if err != nil {
		t.Fatalf("replay after gate/rollback: %v", err)
	}
	if !replayAfter.ChainVerified || len(replayAfter.Items) != 7 {
		t.Fatalf("replay after gate/rollback incomplete: %+v", replayAfter)
	}
}

func TestFeedbackCLIGateCoreDiffFails(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	configPath := writeFeedbackCLIConfig(t, true)
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeFeedbackCLIMetrics(t, baselinePath, feedbackCLIMetrics())
	writeFeedbackCLIMetrics(t, candidatePath, feedbackCLIMetrics())
	out := filepath.Join(dir, "gate.json")
	if _, err := captureGovStdout(t, func() error {
		return cmdFeedbackGate([]string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath, "-scope", scope, "-state-version", "2", "-core-diff-count", "1", "-actor", "alice", "-config", configPath, "-out", out})
	}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	var report feedbackGateReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Verdict != fb.VerdictFail || report.StateVersion != 2 {
		t.Fatalf("core diff must fail without advance: %+v", report)
	}
}
